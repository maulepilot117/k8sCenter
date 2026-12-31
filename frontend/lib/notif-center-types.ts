/** Notification severity levels matching backend notifications.Severity */
export type NotifSeverity = "critical" | "warning" | "info";

/** Notification source subsystems matching backend notifications.Source */
export type NotifSource =
  | "alert"
  | "policy"
  | "gitops"
  | "diagnostic"
  | "scan"
  | "cluster"
  | "audit"
  | "limits"
  | "velero"
  | "certmanager"
  | "external_secrets"
  /** A newer chart version for a Helm release. */
  | "helm"
  /**
   * Rubrik backup events (R24). The feed returns a Rubrik row only to admins
   * and holders of its namespace's Rubrik read grant (KTD11), and its live
   * frame carries the id alone, so clients refetch rather than read it.
   */
  | "rubrik"
  /**
   * An account security alert (passkey plan R20, KTD12): a passkey added or
   * removed, an enrollment link used, the password turned off. The feed
   * returns one only to the user it is about; it is never sent to a channel,
   * so notification rules cannot name it.
   */
  | "security";

/** Notification channel types matching backend notifications.ChannelType */
export type NotifChannelType = "slack" | "email" | "webhook";

/** A single notification from the backend feed. */
export interface AppNotification {
  id: string;
  source: NotifSource;
  severity: NotifSeverity;
  title: string;
  message: string;
  resourceKind?: string;
  resourceNamespace?: string;
  resourceName?: string;
  /** Kubernetes UID (or source-native id, e.g. an Alertmanager fingerprint). Absent when the source has none. */
  resourceUid?: string;
  /** Absent means the local cluster. */
  clusterId?: string;
  createdAt: string;
  /** Absent means unread (Go omitempty omits false). Treat undefined as false. */
  read?: boolean;
}

/** External dispatch channel configuration. */
export interface NotifChannel {
  id: string;
  name: string;
  type: NotifChannelType;
  config: Record<string, unknown>;
  createdBy: string;
  createdAt: string;
  updatedAt?: string;
  updatedBy?: string;
  lastSentAt?: string;
  lastError?: string;
  lastErrorAt?: string;
}

/** Routing rule that maps notifications to channels. */
export interface NotifRule {
  id: string;
  name: string;
  sourceFilter: NotifSource[];
  severityFilter: NotifSeverity[];
  channelId: string;
  channelName?: string;
  enabled: boolean;
  createdBy: string;
  createdAt: string;
  updatedAt?: string;
  updatedBy?: string;
}

/** Input for creating/updating a channel (only mutable fields). */
export interface NotifChannelInput {
  name: string;
  type: NotifChannelType;
  config: Record<string, unknown>;
}

/** Input for creating/updating a rule (only mutable fields). */
export interface NotifRuleInput {
  name: string;
  sourceFilter: NotifSource[];
  severityFilter: NotifSeverity[];
  channelId: string;
  enabled: boolean;
}

/** Query parameters for the notification feed endpoint. */
export interface NotifListParams {
  cursor?: string;
  source?: NotifSource;
  severity?: NotifSeverity;
  read?: "read" | "unread";
  since?: string;
  until?: string;
  limit?: number;
  offset?: number;
}

/** All known notification sources for filter dropdowns. */
export const NOTIF_SOURCES: NotifSource[] = [
  "alert",
  "policy",
  "gitops",
  "diagnostic",
  "scan",
  "cluster",
  "audit",
  "limits",
  "velero",
  "certmanager",
  "external_secrets",
  "helm",
  "rubrik",
  "security",
];

/** Source category labels for grouped UI rendering in notification rules.
 * The source list is no longer flat-flat-readable; categories let operators
 * scan by domain. Order within each category is roughly install-base
 * frequency. "security" is left out: it is never sent to a channel, and the
 * server refuses it in a rule. */
export const NOTIF_SOURCE_CATEGORIES: ReadonlyArray<{
  label: string;
  sources: NotifSource[];
}> = [
  {
    label: "Infrastructure",
    sources: ["cluster", "limits", "scan"],
  },
  {
    label: "Policy",
    sources: ["policy", "diagnostic"],
  },
  {
    label: "Secrets",
    sources: ["certmanager", "external_secrets"],
  },
  {
    label: "Operations",
    sources: ["alert", "audit", "gitops", "helm", "velero", "rubrik"],
  },
];

/** All known notification severities for filter dropdowns. */
export const NOTIF_SEVERITIES: NotifSeverity[] = [
  "critical",
  "warning",
  "info",
];

/** Severity → CSS color variable mapping. */
export const NOTIF_SEVERITY_COLORS: Record<NotifSeverity, string> = {
  critical: "var(--error)",
  warning: "var(--warning)",
  info: "var(--accent)",
};

/** Source → display label mapping. */
export const SOURCE_LABELS: Record<NotifSource, string> = {
  alert: "Alert",
  policy: "Policy",
  gitops: "GitOps",
  diagnostic: "Diagnostic",
  scan: "Security",
  cluster: "Cluster",
  audit: "Audit",
  limits: "Limits",
  velero: "Backup",
  certmanager: "Certificate",
  external_secrets: "External Secrets",
  helm: "Helm",
  rubrik: "Rubrik",
  // "Security" already names vulnerability scans; these are about the
  // reader's own account.
  security: "Account",
};
