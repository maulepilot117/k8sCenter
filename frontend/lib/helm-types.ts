// Wire types for /v1/helm/releases (backend/internal/helm/types.go).

import type { StatusValue } from "@/components/ui/StatusDot.tsx";

export interface HelmReleaseSummary {
  name: string;
  namespace: string;
  revision: number;
  status: string;
  chart: string;
  chartVersion: string;
  appVersion: string;
  icon?: string;
  /** Absent when the release is too large or damaged to read. */
  applyMethod?: "ssa" | "csa";
  updated: string;
}

export interface HelmRevision {
  revision: number;
  status: string;
  chartVersion: string;
  appVersion: string;
  description: string;
  updated: string;
}

export interface HelmResourceRef {
  apiVersion: string;
  kind: string;
  namespace?: string;
  name: string;
}

export interface HelmReleaseDetail extends HelmReleaseSummary {
  /** Absent when unknown. */
  firstDeployed?: string;
  description: string;
  history: HelmRevision[];
  resources: HelmResourceRef[];
  resourcesError?: string;
}

/** The status-dot tone for a Helm release status. */
export function helmStatusTone(
  status: string,
): Exclude<StatusValue, "warning"> {
  if (status === "deployed") return "success";
  if (status === "failed") return "error";
  if (status.startsWith("pending-") || status === "uninstalling") {
    return "info";
  }
  return "neutral";
}

export function helmReleaseHref(namespace: string, name: string): string {
  return `/helm/${encodeURIComponent(namespace)}/${encodeURIComponent(name)}`;
}
