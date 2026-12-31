import { afterEach, beforeEach, describe, expect, test } from "bun:test";
import { renderToString } from "react-dom/server";
import WidgetHost from "@/components/dashboard/WidgetHost.tsx";
// Registers every widget, so the drift guard below sees the real catalog.
import "@/components/dashboard/widgets/index.ts";

const { preloadWidgets } = await import(
  "@/components/dashboard/optional-widget.tsx"
);
await preloadWidgets();

import { selectedCluster } from "@/src/lib/cluster.ts";
import type { CoveredSummary, SectionCoverage } from "./coverage.ts";
import {
  coverageFor,
  coverageMessage,
  formatHealthScore,
  healthUnscoredReason,
  isRenderable,
  observedAgo,
  sectionTone,
  shouldRenderHealth,
  summaryCountLabel,
  WIDGET_SECTIONS,
  withheldReason,
} from "./coverage.ts";
import type { SourceState } from "./data.ts";
import { DASHBOARD_FETCHERS, dashboardData } from "./data.ts";
import { allWidgets, getWidget } from "./registry.ts";
import { sourcesOf } from "./widget-state.ts";

/** React server output separates adjacent text nodes with comment markers; drop them so assertions read the visible text. */
function render(node: Parameters<typeof renderToString>[0]): string {
  return renderToString(node).replaceAll("<!-- -->", "");
}

/**
 * The summary a remote cluster answers with: real node and pod counts, and
 * the backend's placeholder zeroes for everything it could not observe.
 * Those zeroes are the whole reason this module exists -- every assertion
 * that says "no 0" below is asserting that one of them stayed off screen.
 */
function remoteSummary(
  coverage: SectionCoverage[],
  over: Partial<CoveredSummary> = {},
): CoveredSummary {
  return {
    nodes: { total: 3, ready: 3 },
    pods: { total: 42, running: 40, pending: 1, failed: 1 },
    alerts: { active: 0, critical: 0 },
    cpu: {
      percentage: 0,
      used: "N/A",
      total: "12",
      requests: "2",
      limits: "4",
    },
    memory: {
      percentage: 0,
      used: "N/A",
      total: "48Gi",
      requests: "8Gi",
      limits: "16Gi",
    },
    health: undefined,
    coverage,
    ...over,
  };
}

function row(
  section: string,
  status: string,
  over: Partial<SectionCoverage> = {},
): SectionCoverage {
  return {
    section,
    status,
    reasonCode: status === "ok" ? "ok" : "unsupported_platform",
    ...over,
  };
}

/** The coverage block `handleRemoteDashboardSummary` writes in v1. */
const V1_REMOTE: SectionCoverage[] = [
  row("nodes", "ok", { observedAt: "2026-09-27T12:00:00Z" }),
  row("pods", "ok", { observedAt: "2026-09-27T12:00:00Z" }),
  row("services", "ok", { observedAt: "2026-09-27T12:00:00Z" }),
  row("cpu", "unavailable", {
    reasonCode: "metrics_not_configured",
    detail: "metrics are not configured for this cluster",
  }),
  row("memory", "unavailable", {
    reasonCode: "metrics_not_configured",
    detail: "metrics are not configured for this cluster",
  }),
  row("alerts", "unavailable", {
    reasonCode: "alerts_not_configured",
    detail: "no Alertmanager is configured for this cluster",
  }),
  row("health", "unavailable", {
    detail: "remote health scoring is not available yet",
  }),
];

describe("alerts_not_configured", () => {
  test("names the Alertmanager URL, not the Prometheus binding", () => {
    const msg = coverageMessage(
      row("alerts", "unavailable", {
        reasonCode: "alerts_not_configured",
        detail: "no Alertmanager is configured for this cluster",
      }),
    );
    expect(msg).toContain("Alertmanager URL");
    expect(msg).not.toContain("Prometheus");
    expect(msg).not.toContain("Metrics are not configured");
  });

  test("wins over whatever detail the backend wrote", () => {
    const msg = coverageMessage(
      row("alerts", "unavailable", {
        reasonCode: "alerts_not_configured",
        detail: "something else",
      }),
    );
    expect(msg).toContain("Alertmanager URL");
  });

  test("the alerts count is withheld, never shown as zero", () => {
    expect(
      summaryCountLabel(remoteSummary(V1_REMOTE), "alerts", 0, "active alerts")
        .text,
    ).toBe("— active alerts");
  });
});

describe("health (AE3)", () => {
  test("shouldRenderHealth is false for null health", () => {
    expect(shouldRenderHealth(remoteSummary(V1_REMOTE))).toBe(false);
    expect(shouldRenderHealth(null)).toBe(false);
  });

  test("shouldRenderHealth is false when the health coverage row is not ok", () => {
    // Even with a score somehow present: a composite over incomplete inputs
    // is the synthesised reading AE3 forbids.
    for (const status of ["partial", "stale", "unavailable", "forbidden"]) {
      const s = remoteSummary([row("health", status)], {
        health: { score: 88, status: "healthy" } as CoveredSummary["health"],
      });
      expect(shouldRenderHealth(s)).toBe(false);
    }
  });

  test("shouldRenderHealth is true for a local score with no coverage block", () => {
    const s = remoteSummary([], {
      coverage: undefined,
      health: { score: 88, status: "healthy" } as CoveredSummary["health"],
    });
    expect(shouldRenderHealth(s)).toBe(true);
    expect(formatHealthScore(s)).toBe("88");
  });

  test("a remote ok health row with a score renders the score", () => {
    const s = remoteSummary([row("health", "ok")], {
      health: { score: 91, status: "healthy" } as CoveredSummary["health"],
    });
    expect(shouldRenderHealth(s)).toBe(true);
    expect(formatHealthScore(s)).toBe("91");
  });

  test("a remote unavailable health row renders its detail", () => {
    const s = remoteSummary(
      [
        row("health", "unavailable", {
          detail: "the alerts input could not be read",
        }),
      ],
      { health: { score: 0, status: "unknown" } as CoveredSummary["health"] },
    );
    expect(shouldRenderHealth(s)).toBe(false);
    expect(healthUnscoredReason(s)).toBe("The alerts input could not be read.");
  });

  test("null health never renders as zero", () => {
    // The local defect: `computeClusterHealth` answers `score: null` when no
    // weighted signal resolved, and the widget used to print `?? 0`.
    const local = remoteSummary([], {
      coverage: undefined,
      health: { score: null, status: "unknown" } as CoveredSummary["health"],
    });
    expect(formatHealthScore(local)).toBe("—");
    expect(formatHealthScore(remoteSummary(V1_REMOTE))).toBe("—");
  });
});

/**
 * A local health block: all seven signals, the four weighted ones `ok`
 * unless overridden. Mirrors the fixed set `computeClusterHealth` emits.
 */
function localHealth(
  over: Record<
    string,
    { status: "ok" | "skipped" | "unknown"; reason?: string }
  >,
  score: number | null = 88,
): CoveredSummary {
  const names = [
    "nodes",
    "workloads",
    "pods",
    "alerts",
    "certificates",
    "storage",
    "controlPlane",
  ];
  return remoteSummary([], {
    coverage: undefined,
    health: {
      score,
      status: score === null ? "unknown" : "healthy",
      reasons: [],
      signals: names.map((name) => ({
        name,
        score: null,
        status: over[name]?.status ?? "ok",
        reason: over[name]?.reason,
      })),
    },
  });
}

describe("health signals", () => {
  test("an unknown weighted signal withholds the renormalized score", () => {
    // The backend dropped alerts and renormalized: 88 is a number over an
    // input nobody read.
    for (const name of ["nodes", "workloads", "pods", "alerts"]) {
      const s = localHealth({
        [name]: { status: "unknown", reason: "insufficient permissions" },
      });
      expect(shouldRenderHealth(s)).toBe(false);
      expect(formatHealthScore(s)).toBe("—");
    }
  });

  test("the unscored reason names the signal and its reason", () => {
    const s = localHealth({
      alerts: { status: "unknown", reason: "alerting unavailable" },
    });
    expect(healthUnscoredReason(s)).toBe(
      "The alerts signal could not be read (alerting unavailable), so no score is shown.",
    );
    expect(
      healthUnscoredReason(localHealth({ pods: { status: "unknown" } })),
    ).toContain("pods signal");
  });

  test("a skipped signal is intentional and keeps the score", () => {
    const s = localHealth({
      alerts: { status: "skipped", reason: "alerting not configured" },
      workloads: { status: "skipped", reason: "no workloads to evaluate" },
    });
    expect(shouldRenderHealth(s)).toBe(true);
    expect(formatHealthScore(s)).toBe("88");
  });

  test("an unknown flat-deduction signal does not withhold the score", () => {
    // certificates/storage/controlPlane never carry a weight.
    const s = localHealth({ storage: { status: "unknown" } });
    expect(shouldRenderHealth(s)).toBe(true);
  });

  test("the health coverage row outranks a signal reason", () => {
    const s = localHealth({ alerts: { status: "unknown" } });
    s.coverage = V1_REMOTE;
    expect(healthUnscoredReason(s)).toContain(
      "health scoring is not available yet",
    );
  });

  test("a null score with every signal resolved keeps the generic reason", () => {
    expect(healthUnscoredReason(localHealth({}, null))).toBe(
      "Too few health signals resolved to score this cluster.",
    );
  });
});

describe("header counts", () => {
  const now = Date.parse("2026-09-27T12:05:00Z");
  const label = (
    coverage: SectionCoverage[] | undefined,
    section: "nodes" | "pods",
    count: number,
  ) =>
    section === "nodes"
      ? summaryCountLabel(
          remoteSummary([], { coverage }),
          "nodes",
          count,
          "nodes",
          "node",
          now,
        )
      : summaryCountLabel(
          remoteSummary([], { coverage }),
          "pods",
          count,
          "pods",
          "pods",
          now,
        );

  test("local (no coverage) is exactly the pre-coverage text", () => {
    expect(label(undefined, "nodes", 3)).toEqual({
      text: "3 nodes",
      note: null,
    });
    expect(label(undefined, "nodes", 1)).toEqual({
      text: "1 node",
      note: null,
    });
    expect(label(undefined, "nodes", 0)).toEqual({
      text: "0 nodes",
      note: null,
    });
    expect(label(undefined, "pods", 42)).toEqual({
      text: "42 pods",
      note: null,
    });
  });

  test("an ok row is the plain text with no note", () => {
    expect(label(V1_REMOTE, "pods", 42)).toEqual({
      text: "42 pods",
      note: null,
    });
  });

  test("partial is a lower bound with its reason", () => {
    const got = label(
      [row("pods", "partial", { detail: "list truncated after 5000 items" })],
      "pods",
      5000,
    );
    expect(got.text).toBe("≥ 5000 pods");
    expect(got.note).toBe("List truncated after 5000 items.");
    expect(label([row("nodes", "partial")], "nodes", 1).text).toBe("≥ 1 node");
    expect(label([row("nodes", "partial")], "nodes", 1).note).toContain(
      "lower bound",
    );
  });

  test("stale keeps the count and notes the age", () => {
    const got = label(
      [row("nodes", "stale", { observedAt: "2026-09-27T12:00:00Z" })],
      "nodes",
      3,
    );
    expect(got.text).toBe("3 nodes");
    expect(got.note).toContain("5m ago");
  });

  test("unavailable and forbidden withhold the count with the reason", () => {
    const forbidden = label(
      [
        row("pods", "forbidden", {
          detail:
            "you do not have permission to list pods across all namespaces on this cluster",
        }),
      ],
      "pods",
      0,
    );
    expect(forbidden.text).toBe("— pods");
    expect(forbidden.note).toContain("across all namespaces");
    const unavailable = label(
      [
        row("nodes", "unavailable", {
          detail: "list failed on the remote cluster",
        }),
      ],
      "nodes",
      1,
    );
    // Plural even for a would-be count of one: there is no count.
    expect(unavailable.text).toBe("— nodes");
    expect(unavailable.note).toBe("List failed on the remote cluster.");
  });
});

describe("tones (R3)", () => {
  test("all five statuses map to five distinct tones", () => {
    const tones = ["ok", "partial", "unavailable", "forbidden", "stale"].map(
      (s) => sectionTone(row("pods", s)),
    );
    expect(new Set(tones).size).toBe(5);
  });

  test("partial renders differently from unavailable", () => {
    expect(sectionTone(row("pods", "partial"))).toBe("partial");
    expect(sectionTone(row("pods", "unavailable"))).toBe("unavailable");
    expect(isRenderable("partial")).toBe(true);
    expect(isRenderable("unavailable")).toBe(false);
  });

  test("forbidden renders differently from unavailable", () => {
    expect(sectionTone(row("pods", "forbidden"))).toBe("forbidden");
    expect(isRenderable("forbidden")).toBe(false);
    expect(coverageMessage(row("pods", "forbidden"))).not.toBe(
      coverageMessage(row("pods", "unavailable")),
    );
  });

  test("stale carries and formats observedAt", () => {
    const now = Date.parse("2026-09-27T12:05:00Z");
    const cov = row("nodes", "stale", { observedAt: "2026-09-27T12:00:00Z" });
    expect(observedAgo(cov, now)).toBe("5m ago");
    expect(coverageMessage(cov, now)).toContain("5m ago");
    expect(isRenderable(sectionTone(cov))).toBe(true);
  });

  test("a stale row with no usable timestamp does not claim to be new", () => {
    expect(observedAgo(row("nodes", "stale"))).toBeNull();
    expect(
      observedAgo(row("nodes", "stale", { observedAt: "not a time" })),
    ).toBeNull();
    expect(coverageMessage(row("nodes", "stale"))).not.toContain("0s");
  });

  test("unknown status falls back safely", () => {
    const cov = row("pods", "exploded");
    expect(() => sectionTone(cov)).not.toThrow();
    expect(sectionTone(cov)).toBe("unavailable");
    expect(coverageMessage({ ...cov, detail: undefined })).toBe(
      "Not available on this cluster.",
    );
  });

  test("a missing or malformed coverage block renders normally", () => {
    expect(coverageFor(null, "pods")).toBeNull();
    expect(
      coverageFor({ coverage: "nope" } as unknown as CoveredSummary, "pods"),
    ).toBeNull();
    expect(sectionTone(null)).toBe("ok");
  });

  test("the backend detail wins over generic copy", () => {
    expect(
      coverageMessage(
        row("pods", "forbidden", {
          detail:
            "you do not have permission to list pods across all namespaces on this cluster",
        }),
      ),
    ).toBe(
      "You do not have permission to list pods across all namespaces on this cluster.",
    );
  });

  test("metrics_not_configured renders a plain sentence, and an ok cpu row none", () => {
    expect(
      coverageMessage(
        row("cpu", "unavailable", { reasonCode: "metrics_not_configured" }),
      ),
    ).toBe("Metrics are not configured for this cluster.");
    expect(coverageMessage(row("cpu", "ok"))).toBe("");
  });

  test("withheldReason gives the reason for an unobservable section only", () => {
    const s = remoteSummary(V1_REMOTE);
    expect(withheldReason(s, "cpu")).toContain(
      "Metrics are not configured for this cluster.",
    );
    expect(withheldReason(s, "nodes")).toBeNull();
    expect(withheldReason(localSummary(), "cpu")).toBeNull();
  });
});

/**
 * A local summary with observed usage. The local path carries no coverage
 * block, so the cpu/memory payload itself is the only signal of whether
 * usage was read.
 */
function localSummary(over: Partial<CoveredSummary> = {}): CoveredSummary {
  return remoteSummary([], {
    coverage: undefined,
    cpu: {
      percentage: 37,
      used: "4.4 cores",
      total: "12.0 cores",
      requests: "2.0 cores",
      limits: "4.0 cores",
    },
    memory: {
      percentage: 61,
      used: "29.3 Gi",
      total: "48.0 Gi",
      requests: "8.0 Gi",
      limits: "16.0 Gi",
    },
    ...over,
  });
}

/** The payload `utilizationFrom` writes when no usage percentage was read. */
const UNOBSERVED = {
  percentage: 0,
  used: "N/A",
  total: "12.0 cores",
  requests: "2.0 cores",
  limits: "4.0 cores",
};

describe("unobserved usage (local, no Prometheus)", () => {
  test("the N/A sentinel withholds cpu and memory with no coverage block", () => {
    const s = localSummary({ cpu: UNOBSERVED, memory: UNOBSERVED });
    expect(withheldReason(s, "cpu")).toContain("Prometheus");
    expect(withheldReason(s, "memory")).toContain("Prometheus");
  });

  test("a missing cpu or memory block is withheld as no capacity, not zero", () => {
    // utilizationFrom omits the block when nodes report no allocatable
    // capacity; that is not a Prometheus problem and must not say it is.
    const s = localSummary({ cpu: null, memory: null });
    for (const section of ["cpu", "memory"] as const) {
      const reason = withheldReason(s, section);
      expect(reason).toContain("allocatable");
      expect(reason).not.toContain("Prometheus");
    }
  });

  test("a real zero percentage is data and is shown", () => {
    const s = localSummary({ cpu: { ...UNOBSERVED, used: "0m" } });
    expect(withheldReason(s, "cpu")).toBeNull();
  });

  test("the sentinel only gates cpu and memory", () => {
    const s = localSummary({ cpu: UNOBSERVED });
    expect(withheldReason(s, "pods")).toBeNull();
    expect(withheldReason(s, "nodes")).toBeNull();
  });

  test("a coverage row's reason outranks the sentinel's", () => {
    expect(withheldReason(remoteSummary(V1_REMOTE), "cpu")).toContain(
      "Metrics are not configured for this cluster.",
    );
  });
});

describe("drift guard", () => {
  test("every summary-backed widget declares the section it headlines", () => {
    // `bun test` shares one module registry across files, so the registry
    // also holds whatever other test files registered -- every one of them
    // named `fixture-*` -- and which of those are present depends on file
    // order. The guard is about the shipped catalog only.
    const summaryWidgets = allWidgets()
      .filter((d) => !d.id.startsWith("fixture-"))
      .filter((d) => sourcesOf(d).includes("dashboard-summary"))
      .map((d) => d.id)
      .sort();
    expect(summaryWidgets.length).toBeGreaterThan(0);
    expect(Object.keys(WIDGET_SECTIONS).sort()).toEqual(summaryWidgets);
  });
});

describe("summary fetcher", () => {
  let calls: Array<{ url: string; cluster: string | null }> = [];
  const original = globalThis.fetch;
  const originalCluster = selectedCluster.peek();

  beforeEach(() => {
    calls = [];
    globalThis.fetch = ((input: string | URL | Request, init?: RequestInit) => {
      calls.push({
        url: String(input),
        cluster: new Headers(init?.headers).get("X-Cluster-ID"),
      });
      return Promise.resolve(
        new Response(JSON.stringify({ data: {} }), {
          status: 200,
          headers: { "Content-Type": "application/json" },
        }),
      );
    }) as typeof globalThis.fetch;
  });

  afterEach(() => {
    globalThis.fetch = original;
    selectedCluster.value = originalCluster;
  });

  test("opts in to coverage for a remote cluster, pinned to that cluster", async () => {
    selectedCluster.value = "abc123";
    await DASHBOARD_FETCHERS["dashboard-summary"](
      new AbortController().signal,
      "1h",
      {},
    );
    expect(calls).toHaveLength(1);
    expect(calls[0].url).toContain("/v1/cluster/dashboard-summary?coverage=1");
    expect(calls[0].cluster).toBe("abc123");
  });

  test("leaves the local request exactly as it was", async () => {
    selectedCluster.value = "local";
    await DASHBOARD_FETCHERS["dashboard-summary"](
      new AbortController().signal,
      "1h",
      {},
    );
    expect(calls[0].url).toMatch(/\/v1\/cluster\/dashboard-summary$/);
    expect(calls[0].cluster).toBe("local");
  });
});

/** Seeds the summary source the way a landed fetch would. */
function seedSummary(data: CoveredSummary | null): void {
  dashboardData.signalFor("dashboard-summary").value = {
    data,
    error: null,
    errorKind: null,
    loading: false,
    range: "1h",
  } satisfies SourceState;
}

function registered(id: string) {
  const def = getWidget(id);
  if (def === undefined) throw new Error(`${id} is not registered`);
  return def;
}

/** Renders a widget through the host, the way the grid does. */
function host(id: string): string {
  return render(<WidgetHost def={registered(id)} />);
}

/** Renders a widget's body alone, bypassing the host's gate. */
function body(id: string): string {
  return render(registered(id).render({ mode: "normal", params: {} }));
}

describe("WidgetHost gating (AE3)", () => {
  afterEach(() => seedSummary(null));

  test("an unavailable section replaces the card with its reason, not a zero", () => {
    seedSummary(remoteSummary(V1_REMOTE));
    const html = host("cpu-tile");
    expect(html).toContain('data-widget-state="coverage-unavailable"');
    expect(html).toContain("Metrics are not configured for this cluster.");
    expect(html).not.toContain(">0<");
  });

  test("alerts on a remote cluster never read as zero active alerts", () => {
    seedSummary(remoteSummary(V1_REMOTE));
    const html = host("active-alerts");
    expect(html).toContain('data-widget-state="coverage-unavailable"');
    expect(html).toContain("Alertmanager");
    expect(html).not.toContain("Prometheus");
  });

  test("the health card shows no score on a remote cluster", () => {
    seedSummary(remoteSummary(V1_REMOTE));
    const html = host("cluster-health");
    expect(html).toContain('data-widget-state="coverage-unavailable"');
    expect(html).not.toContain("UNKNOWN");
  });

  test("forbidden renders a different card from unavailable", () => {
    seedSummary(
      remoteSummary([
        row("pods", "forbidden", {
          reasonCode: "authz_namespace_scoped",
          detail:
            "you do not have permission to list pods across all namespaces on this cluster",
        }),
      ]),
    );
    const html = host("pods-tile");
    expect(html).toContain('data-widget-state="coverage-forbidden"');
    expect(html).toContain("across all namespaces");
  });

  test("partial renders the value under a lower-bound notice", () => {
    seedSummary(
      remoteSummary([
        row("pods", "partial", { detail: "list truncated after 5000 items" }),
      ]),
    );
    const html = host("pods-tile");
    expect(html).toContain('data-widget-state="ready"');
    expect(html).toContain('data-testid="widget-coverage-partial"');
    expect(html).toContain("42");
  });

  test("stale renders the value with its observation age", () => {
    seedSummary(
      remoteSummary([
        row("pods", "stale", { observedAt: "2020-01-01T00:00:00Z" }),
      ]),
    );
    const html = host("pods-tile");
    expect(html).toContain('data-testid="widget-coverage-stale"');
    expect(html).toContain("ago");
  });

  test("a local summary renders exactly as before", () => {
    seedSummary(remoteSummary([], { coverage: undefined }));
    const html = host("pods-tile");
    expect(html).toContain('data-widget-state="ready"');
    expect(html).not.toContain("widget-coverage");
  });
});

describe("widget bodies", () => {
  afterEach(() => seedSummary(null));

  test("a local null health score renders as unknown, not a zero gauge", () => {
    seedSummary(
      remoteSummary([], {
        coverage: undefined,
        health: { score: null, status: "unknown" } as CoveredSummary["health"],
      }),
    );
    const html = body("cluster-health");
    // No ring at all -- an empty ring reads as a score of zero -- and the
    // em-dash where the number would be.
    expect(html).toContain('data-testid="health-unscored"');
    expect(html).not.toContain('data-chart="gauge"');
    expect(html).toContain(">—<");
  });

  test("a local health score still draws its gauge", () => {
    seedSummary(
      remoteSummary([], {
        coverage: undefined,
        health: { score: 92, status: "healthy" } as CoveredSummary["health"],
      }),
    );
    const html = body("cluster-health");
    expect(html).toContain('data-chart="gauge"');
    expect(html).toContain(">92<");
    expect(html).not.toContain("health-unscored");
  });

  test("the nodes card on a local cluster shows its percentages", () => {
    seedSummary(
      remoteSummary([], {
        coverage: undefined,
        cpu: {
          percentage: 37,
          used: "4",
          total: "12",
          requests: "2",
          limits: "4",
        },
      }),
    );
    expect(body("nodes")).toContain(">37%<");
  });

  test("local CPU and memory tiles without Prometheus show no 0%", () => {
    seedSummary(localSummary({ cpu: UNOBSERVED, memory: UNOBSERVED }));
    for (const id of ["cpu-tile", "memory-tile"]) {
      const html = host(id);
      expect(html).toContain('data-widget-state="ready"');
      expect(html).not.toContain(">0<");
      expect(html).not.toContain(">%<");
      expect(html).toContain(">—<");
      // The dash carries its reason, as the Nodes card's bars do.
      expect(html).toContain('title="No usage metrics: Prometheus');
    }
  });

  test("local CPU and memory tiles with usage show their percentages", () => {
    seedSummary(localSummary());
    for (const [id, pct] of [
      ["cpu-tile", 37],
      ["memory-tile", 61],
    ] as const) {
      const html = body(id);
      expect(html).toContain(`>${pct}<`);
      expect(html).not.toContain("title=");
    }
  });

  test("the nodes card on a local cluster without Prometheus shows no 0%", () => {
    seedSummary(localSummary({ cpu: UNOBSERVED, memory: UNOBSERVED }));
    const html = body("nodes");
    expect(html).not.toContain(">0%<");
    expect(html).toContain(">—<");
    expect(html).toContain("Prometheus");
    expect(html).toContain("3/3");
  });

  test("the nodes card withholds CPU and memory it could not observe", () => {
    seedSummary(remoteSummary(V1_REMOTE));
    const html = body("nodes");
    expect(html).not.toContain(">0%<");
    expect(html).toContain(">—<");
    expect(html).toContain("Metrics are not configured for this cluster.");
    expect(html).toContain("3/3");
  });

  test("the nodes card withholds a forbidden pod count", () => {
    seedSummary({
      ...localSummary(),
      coverage: [
        row("nodes", "ok"),
        row("cpu", "ok"),
        row("memory", "ok"),
        row("pods", "forbidden", {
          detail: "you may not list pods across all namespaces here",
        }),
      ],
    });
    const html = body("nodes");
    // CPU and memory are ok here, so the only dash is the pods bar.
    expect(html).toContain(">—<");
    expect(html).toContain("You may not list pods across all namespaces here.");
    expect(html).not.toContain(">42<");
  });

  test("the health checklist dashes an unread alerts signal, never 0", () => {
    seedSummary(
      localHealth({
        alerts: { status: "unknown", reason: "alerting unavailable" },
      }),
    );
    const html = body("cluster-health");
    expect(html).toContain("Critical alerts");
    expect(html).toContain(">—<");
    expect(html).toContain("alerting unavailable");
    // No score either: the alerts weight was renormalized away.
    expect(html).toContain('data-testid="health-unscored"');
    expect(html).not.toContain(">88<");
    // The other two rows were observed and still read as numbers.
    expect(html).toContain(">3/3<");
    expect(html).toContain(">1<");
  });

  test("a skipped alerts signal dashes the row but keeps the score", () => {
    seedSummary(
      localHealth({
        alerts: { status: "skipped", reason: "alerting not configured" },
      }),
    );
    const html = body("cluster-health");
    expect(html).toContain(">88<");
    expect(html).toContain(">—<");
    expect(html).not.toContain(">0<");
    // Neutral, not amber: nothing was left unread, there was nothing to read.
    expect(html).toContain('color:var(--text-muted)">—<');
  });

  test("a skipped pods signal still shows the failed-pod count it read", () => {
    // Skipped pods means no Running/Pending pod -- the list was read.
    seedSummary(
      localHealth({
        pods: { status: "skipped", reason: "no eligible pods" },
      }),
    );
    const html = body("cluster-health");
    expect(html).not.toContain(">—<");
    expect(html).toContain(">1<");
  });

  test("the failed-pod row names pods and links to the filtered pod list", () => {
    // pods.failed counts every pod in phase Failed -- mostly Job leftovers --
    // so the row must not read as degraded workloads.
    seedSummary(localHealth({}));
    const html = body("cluster-health");
    expect(html).toContain("Failed pods");
    expect(html).not.toContain("Workloads degraded");
    // namespace=all: the count is cluster-wide, so the list must be too.
    expect(html).toContain(
      'href="/workloads/pods?status=failed&amp;namespace=all"',
    );
  });

  test("with every signal ok the checklist is unchanged", () => {
    seedSummary(localHealth({}));
    const html = body("cluster-health");
    expect(html).toContain(">88<");
    expect(html).toContain(">3/3<");
    expect(html).toContain(">1<");
    expect(html).toContain(">0<");
    expect(html).not.toContain(">—<");
  });
});
