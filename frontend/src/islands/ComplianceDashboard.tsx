import { useCallback, useEffect, useState } from "react";
import BarRow from "@/components/charts/BarRow.tsx";
import { Button } from "@/components/ui/Button.tsx";
import { DeferredPanel } from "@/components/ui/DeferredPanel.tsx";
import { GaugeRing } from "@/components/ui/GaugeRing.tsx";
import { RemoteRefreshHint } from "@/components/ui/LiveBadge.tsx";
import PageHeader from "@/components/ui/PageHeader.tsx";
import {
  SEVERITY_ORDER,
  SeverityBadge,
} from "@/components/ui/PolicyBadges.tsx";
import { Spinner } from "@/components/ui/Spinner.tsx";
import WidgetShell from "@/components/ui/WidgetShell.tsx";
import { apiGet } from "@/lib/api.ts";
import {
  failingPolicies,
  scopeViolations,
  worstResources,
} from "@/lib/compliance-violations.ts";
import { resourceHref } from "@/lib/k8s-links.ts";
import type {
  ComplianceScore,
  NormalizedViolation,
} from "@/lib/policy-types.ts";
import { scoreColor } from "@/lib/score-color.ts";
import { useWsRefetch } from "@/lib/useWsRefetch.ts";
import { IS_BROWSER } from "@/src/lib/is-browser.ts";
import { selectedNamespace } from "@/src/lib/namespace.ts";
import { useIsClient } from "@/src/lib/use-is-client.ts";
import { useSignalValue } from "@/src/lib/use-signal-value.ts";

const loadTrend = () => import("@/src/islands/ComplianceTrendChart.tsx");

const TOP_POLICIES = 5;
const TOP_RESOURCES = 8;

export default function ComplianceDashboard() {
  const [scores, setScores] = useState<ComplianceScore[]>([]);
  const [violations, setViolations] = useState<
    NormalizedViolation[] | null | undefined
  >();
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [refreshing, setRefreshing] = useState(false);
  const isClient = useIsClient();

  // "all" = cluster-wide; a specific namespace scopes the score server-side.
  const ns = useSignalValue(selectedNamespace);

  const fetchData = useCallback(async () => {
    try {
      // Peek the live value (not the render-time closure) so WS-triggered
      // refetches also pick up the currently selected namespace.
      const current = selectedNamespace.peek();
      const qs =
        current && current !== "all"
          ? `?namespace=${encodeURIComponent(current)}`
          : "";
      const res = await apiGet<ComplianceScore | ComplianceScore[]>(
        `/v1/policies/compliance${qs}`,
      );
      // Backend returns a single scoped object (cluster-wide or namespace).
      setScores(
        Array.isArray(res.data) ? res.data : res.data ? [res.data] : [],
      );
      setError(null);
    } catch {
      setError("Failed to load compliance data");
    }
  }, []);

  // Violations power the "what's in violation" preview. Fetched once (the
  // full RBAC-filtered list) and filtered client-side by the picker, so a
  // namespace change needs no refetch. A failure is not fatal, since the score
  // is the primary content, but the preview says so: undefined is loading, null is failed.
  const fetchViolations = useCallback(async () => {
    try {
      const res = await apiGet<NormalizedViolation[]>(
        "/v1/policies/violations",
      );
      setViolations(Array.isArray(res.data) ? res.data : []);
    } catch {
      setViolations(null);
    }
  }, []);

  // Refetch the score on mount and whenever the namespace picker changes.
  // biome-ignore lint/correctness/useExhaustiveDependencies: fetchData reads the picker itself; ns is here so a change refetches
  useEffect(() => {
    if (!IS_BROWSER) return;
    fetchData().then(() => {
      setLoading(false);
    });
  }, [fetchData, ns]);

  // Load the violations list once on mount (filtered client-side by scope).
  useEffect(() => {
    if (!IS_BROWSER) return;
    fetchViolations();
  }, [fetchViolations]);

  useWsRefetch(
    () => Promise.all([fetchData(), fetchViolations()]).then(() => {}),
    [
      ["compliance-policyreports", "policyreports", ""],
      ["compliance-clusterpolicyreports", "clusterpolicyreports", ""],
    ],
    5000,
  );

  async function handleRefresh() {
    setRefreshing(true);
    await Promise.all([fetchData(), fetchViolations()]);
    setRefreshing(false);
  }

  if (!isClient) return null;

  // Backend echoes the requested scope ("" for cluster-wide, else the
  // namespace). Match it back, falling back to the first row for robustness.
  const activeScope = ns === "all" ? "" : ns;
  const primaryScore =
    scores.find(
      (s) =>
        s.scope === activeScope ||
        (activeScope === "" && s.scope === "cluster"),
    ) ?? scores[0];
  const scoped = ns !== "all";

  // Derive the "what's in violation" preview from the full list, scoped the
  // same way the score is (namespace-strict), so the two always agree.
  const scopedViolations = scopeViolations(violations ?? [], ns);
  const topPolicies = failingPolicies(scopedViolations, TOP_POLICIES);
  const topResources = worstResources(scopedViolations, TOP_RESOURCES);
  const violationsHref = scoped
    ? `/security/violations?namespace=${encodeURIComponent(ns)}`
    : "/security/violations";

  return (
    <div>
      <PageHeader
        title="Compliance"
        description={
          scoped
            ? `Share of policies with no violations in ${ns}, weighted by severity`
            : "Share of policies with no violations, weighted by severity"
        }
      >
        <RemoteRefreshHint />
        {!loading && (
          <Button variant="ghost" onClick={handleRefresh} disabled={refreshing}>
            {refreshing ? "Refreshing…" : "Refresh"}
          </Button>
        )}
      </PageHeader>

      {loading && (
        <div className="flex justify-center py-12">
          <Spinner className="text-brand" />
        </div>
      )}

      {error && (
        <p className="text-sm py-4" style={{ color: "var(--error)" }}>
          {error}
        </p>
      )}

      {!loading && !error && !primaryScore && (
        <WidgetShell>
          <div style={{ textAlign: "center", padding: "32px 0" }}>
            <p style={{ color: "var(--text-muted)" }}>
              No compliance data. Install a policy engine and define policies to
              see a score.
            </p>
          </div>
        </WidgetShell>
      )}

      {!loading && !error && primaryScore && (
        <div className="flex flex-col gap-5">
          {/* Cluster overview */}
          <div className="grid grid-cols-1 gap-5 lg:grid-cols-3">
            {/* Score ring */}
            <div className="min-w-0">
              <WidgetShell title={scoped ? `Score for ${ns}` : "Cluster score"}>
                <div className="flex flex-col items-center justify-center">
                  <GaugeRing
                    value={primaryScore.score}
                    size={140}
                    strokeWidth={10}
                    color={scoreColor(primaryScore.score)}
                    label="weighted"
                    valueSize="28px"
                  />
                  <p className="mt-3 text-sm text-text-secondary">
                    {primaryScore.pass} of {primaryScore.total} policies pass
                    {primaryScore.warn > 0 && `, ${primaryScore.warn} warnings`}
                  </p>
                </div>
              </WidgetShell>
            </div>

            {/* Severity breakdown */}
            <div className="min-w-0 lg:col-span-2">
              <WidgetShell title="Policies passing, by severity">
                <div>
                  {SEVERITY_ORDER.map((sev) => {
                    const counts = primaryScore.bySeverity?.[sev] ?? {
                      pass: 0,
                      fail: 0,
                      total: 0,
                    };
                    if (counts.total === 0) return null;
                    return (
                      <BarRow
                        key={sev}
                        label={sev.charAt(0).toUpperCase() + sev.slice(1)}
                        labelWidth={72}
                        value={counts.pass}
                        max={counts.total}
                        suffix={`${counts.pass} of ${counts.total}`}
                      />
                    );
                  })}
                  {!primaryScore.bySeverity && (
                    <p className="text-xs text-text-muted">
                      No severity breakdown available.
                    </p>
                  )}
                </div>
              </WidgetShell>
            </div>
          </div>

          {/* What's in violation */}
          {violations === undefined ? null : violations === null ? (
            <WidgetShell title="Violations">
              <p className="m-0 text-sm text-text-muted">
                Could not load violations. Use Refresh to try again.
              </p>
            </WidgetShell>
          ) : scopedViolations.length === 0 ? (
            <WidgetShell title="Violations">
              <p className="text-sm text-text-muted py-2">
                No active violations in{" "}
                {scoped ? `namespace "${ns}"` : "the cluster"}.
              </p>
            </WidgetShell>
          ) : (
            <div
              style={{
                display: "flex",
                flexDirection: "column",
                gap: "12px",
              }}
            >
              <div className="grid grid-cols-1 gap-5 lg:grid-cols-3">
                {/* Failing policies — grouped by impact */}
                <div className="min-w-0">
                  <WidgetShell title="Failing policies">
                    <div className="space-y-2">
                      {topPolicies.map((g) => (
                        <div key={g.policy} className="flex items-center gap-3">
                          <span
                            className="text-sm font-medium flex-1 truncate"
                            style={{ color: "var(--text-primary)" }}
                            title={g.policy}
                          >
                            {g.policy}
                          </span>
                          <SeverityBadge severity={g.severity} />
                          <span className="text-xs text-text-muted w-24 whitespace-nowrap text-right tabular-nums">
                            {g.count}{" "}
                            {g.count === 1 ? "violation" : "violations"}
                          </span>
                        </div>
                      ))}
                    </div>
                  </WidgetShell>
                </div>

                {/* Worst individual violating resources */}
                <div className="min-w-0 lg:col-span-2">
                  <WidgetShell title="Most severe violations">
                    <div className="space-y-3">
                      {topResources.map((vio, i) => {
                        const href = resourceHref(
                          vio.kind,
                          vio.namespace,
                          vio.name,
                        );
                        const label = (
                          <span
                            className="font-mono text-xs font-medium"
                            style={{
                              color: href
                                ? "var(--accent)"
                                : "var(--text-primary)",
                            }}
                          >
                            {vio.kind}/{vio.name}
                          </span>
                        );
                        return (
                          <div
                            // biome-ignore lint/suspicious/noArrayIndexKey: the same policy can hit one resource twice, so no field set is unique
                            key={`${vio.kind}-${vio.namespace}-${vio.name}-${vio.policy}-${i}`}
                            className="flex items-start gap-3"
                          >
                            <div className="flex-1 min-w-0">
                              <div className="flex items-center gap-2 flex-wrap">
                                {href ? (
                                  <a href={href} className="hover:underline">
                                    {label}
                                  </a>
                                ) : (
                                  label
                                )}
                                {vio.namespace && (
                                  <span className="text-xs text-text-muted">
                                    {vio.namespace}
                                  </span>
                                )}
                                <SeverityBadge severity={vio.severity} />
                              </div>
                              <p
                                className="text-xs text-text-muted truncate"
                                title={vio.message}
                              >
                                {vio.policy}
                                {vio.message ? `: ${vio.message}` : ""}
                              </p>
                            </div>
                          </div>
                        );
                      })}
                    </div>
                  </WidgetShell>
                </div>
              </div>

              <a
                href={violationsHref}
                className="text-sm hover:underline self-start"
                style={{ color: "var(--accent)" }}
              >
                View all violations
              </a>
            </div>
          )}

          {/* Compliance trend chart */}
          <DeferredPanel
            label="compliance trend"
            load={loadTrend}
            panelProps={{}}
          />
        </div>
      )}
    </div>
  );
}
