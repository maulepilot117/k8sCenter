// Wire types for /v1/helm/releases (backend/internal/helm/types.go).

import type { StatusValue } from "@/components/ui/StatusDot.tsx";
import { ApiError } from "@/lib/api.ts";
import { LOCAL_CLUSTER_ID } from "@/src/lib/cluster.ts";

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
  /** Absent when the backend has no PostgreSQL. */
  tracking?: HelmTracking;
}

export interface HelmSourceCandidate {
  ref: string;
  displayName: string;
  publisher: string;
  verified: boolean;
}

/** Mirrors the Status constants in backend/internal/helm/store.go. */
export type HelmTrackingStatus =
  | "pending"
  | "unlinked"
  | "linked"
  | "ambiguous"
  | "none"
  | "unreachable"
  | "error";

export interface HelmTracking {
  source?: {
    kind: "artifacthub" | "repo" | "repository" | "oci";
    ref: string;
    method: "matched" | "manual";
  };
  status: HelmTrackingStatus;
  latest?: string;
  updateAvailable: boolean;
  comparable: boolean;
  checkedAt?: string;
  lastSeen: string;
  candidates?: HelmSourceCandidate[];
}

/** GET /helm/releases/{ns}/{name}/source. */
export interface HelmSourceInfo {
  link?: {
    kind: "artifacthub" | "repo" | "repository" | "oci";
    ref: string;
    chart: string;
    method: "matched" | "manual";
    linkedBy: string;
    linkedAt: string;
  };
  candidates: HelmSourceCandidate[];
}

/** GET /helm/artifacthub/search rows. */
export interface HelmSearchResult {
  ref: string;
  repo: { displayName: string; verified: boolean };
  version: string;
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
  /** Set when a GitOps tool (or k8sCenter itself) owns the release. */
  managedBy?: HelmManagedBy;
  /** The latest write started here, kept for an hour. */
  lastWrite?: HelmLastWrite;
}

export interface HelmLastWrite {
  action: "install" | "upgrade" | "rollback" | "uninstall";
  state: "running" | "succeeded" | "failed";
  /** The revision the write replaces; 0 for an install. */
  fromRevision: number;
  at: string;
  /** Why it failed, in fixed text. */
  message?: string;
}

export interface HelmManagedBy {
  tool: "flux" | "argocd" | "k8scenter";
  namespace?: string;
  name?: string;
}

/** GET .../versions: newest first. */
export interface HelmUpgradeVersions {
  deployed: string;
  versions: string[];
}

export interface HelmUpgradePreview {
  fromVersion: string;
  toVersion: string;
  /** The revision the preview diffed; sent back as expectRevision. */
  revision: number;
  values: string;
  valuesDiff: string;
  valuesDiffTruncated: boolean;
  manifestDiff: string;
  manifestDiffTruncated: boolean;
  changelog: string;
  home: string;
  /** sha256 of the chart archive reviewed; sent back so the apply uses it. */
  chartDigest: string;
}

export interface HelmRollbackPreview {
  fromRevision: number;
  toRevision: number;
  fromVersion: string;
  toVersion: string;
  valuesDiff: string;
  valuesDiffTruncated: boolean;
  manifestDiff: string;
  manifestDiffTruncated: boolean;
}

/** 202 from upgrade and rollback: the revision being replaced. */
export interface HelmWriteAccepted {
  revision: number;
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

/** A release's page; a remote `cluster` is named so the page can say when
 * it is not the selected one (notification links). */
export function helmReleaseHref(
  namespace: string,
  name: string,
  cluster?: string,
): string {
  const path = `/helm/${encodeURIComponent(namespace)}/${encodeURIComponent(name)}`;
  return cluster && cluster !== LOCAL_CLUSTER_ID
    ? `${path}?cluster=${encodeURIComponent(cluster)}`
    : path;
}

/** Where the detail page's Source section is, for list links. */
export function helmSourceHref(namespace: string, name: string): string {
  return `${helmReleaseHref(namespace, name)}#source`;
}

/** The server's own message for an error, not "API error 429: ...". */
export function helmErrorMessage(err: unknown, fallback: string): string {
  if (err instanceof ApiError) return err.detail || fallback;
  return err instanceof Error ? err.message : fallback;
}

/** Which upstream could not be reached: the linked repository, else Artifact
 * Hub (which also finds a source when there is no link). */
export function helmUnreachableLabel(sourceKind?: string): string {
  return sourceKind && sourceKind !== "artifacthub"
    ? "Repository unreachable"
    : "Artifact Hub unreachable";
}

/** "Kind: what" for a source link. `repoName` is the admin repository's name
 * for a `repository` link; without it the id shows. */
export function helmSourceLabel(
  kind: string,
  ref: string,
  repoName?: string,
): string {
  switch (kind) {
    case "repo":
      return `Repository: ${ref}`;
    case "repository":
      return `Repository: ${repoName ?? `#${ref}`}`;
    case "oci":
      return `OCI registry: ${ref}`;
    default:
      return `Artifact Hub: ${ref}`;
  }
}

/** What a tracking status means, for the detail page's Source section. */
export function helmStatusExplanation(
  status: HelmTrackingStatus,
  sourceKind?: string,
): string | null {
  switch (status) {
    case "ambiguous":
      return "Pick a source — several packages match this chart.";
    case "none":
      return "No source found for this chart.";
    case "unlinked":
      return "Unlinked — no source is being tracked.";
    case "unreachable":
      return `${helmUnreachableLabel(sourceKind)}.`;
    case "pending":
      return "Not checked yet.";
    case "error":
      return "The last version check failed.";
    default:
      return null;
  }
}

/** GET /v1/helm/repositories rows (no credentials). */
export interface HelmRepositoryOption {
  id: number;
  name: string;
  kind: "http" | "oci";
  url: string;
}

/** GET /v1/settings/helm-repositories rows (admin). */
export interface HelmRepository extends HelmRepositoryOption {
  username: string;
  hasPassword: boolean;
  createdBy: string;
  createdAt: string;
  updatedAt: string;
}

/** Where an install takes its chart from (backend ChartSource). */
export interface HelmChartSource {
  kind: "artifacthub" | "repo" | "repository" | "oci";
  ref: string;
  chart: string;
}

/** POST /helm/charts/defaults. */
export interface HelmChartDefaults {
  values: string;
  chartDigest: string;
  description: string;
  home: string;
}

/** POST /helm/install/preview: Secret data masked. */
export interface HelmInstallPreview {
  manifest: string;
  manifestTruncated: boolean;
  notes: string;
  chartDigest: string;
}
