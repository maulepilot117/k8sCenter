package audit

import (
	"context"
	"log/slog"
	"time"
)

// Action represents an auditable operation.
type Action string

const (
	ActionCreate              Action = "create"
	ActionUpdate              Action = "update"
	ActionDelete              Action = "delete"
	ActionReveal              Action = "reveal" // secret reveal
	ActionApply               Action = "apply"  // YAML server-side apply
	ActionLogin               Action = "login"
	ActionLogout              Action = "logout"
	ActionRefresh             Action = "refresh"
	ActionSetup               Action = "setup"
	ActionAlertRuleCreate     Action = "alert_rule_create"
	ActionAlertRuleUpdate     Action = "alert_rule_update"
	ActionAlertRuleDelete     Action = "alert_rule_delete"
	ActionAlertSettingsUpdate Action = "alert_settings_update"
	ActionAlertTest           Action = "alert_test"
	ActionReadLogs            Action = "read_logs"
	ActionAgentExec           Action = "agent_exec"
	ActionGitOpsSync          Action = "gitops_sync"
	ActionGitOpsSuspend       Action = "gitops_suspend"
	ActionGitOpsResume        Action = "gitops_resume"
	ActionGitOpsRollback      Action = "gitops_rollback"

	// Velero actions
	ActionVeleroBackupCreate    Action = "velero_backup_create"
	ActionVeleroBackupDelete    Action = "velero_backup_delete"
	ActionVeleroRestoreCreate   Action = "velero_restore_create"
	ActionVeleroScheduleCreate  Action = "velero_schedule_create"
	ActionVeleroScheduleUpdate  Action = "velero_schedule_update"
	ActionVeleroScheduleDelete  Action = "velero_schedule_delete"
	ActionVeleroScheduleTrigger Action = "velero_schedule_trigger"
	ActionVeleroBackupLogs      Action = "velero_backup_logs"

	// Cert-manager actions
	ActionCertRenew   Action = "cert_renew"
	ActionCertReissue Action = "cert_reissue"

	// External Secrets Operator actions (Phase E)
	ActionESOForceSync            Action = "eso_force_sync"
	ActionESOBulkRefresh          Action = "eso_bulk_refresh"
	ActionESOBulkRefreshNamespace Action = "eso_bulk_refresh_namespace"

	// Rubrik Security Cloud backup provider actions. The connection actions
	// never carry the client secret in Detail.
	ActionRubrikConnectionUpdate Action = "rubrik_connection_update"
	ActionRubrikConnectionDelete Action = "rubrik_connection_delete"
	ActionRubrikMappingUpdate    Action = "rubrik_mapping_update"
	ActionRubrikMappingDelete    Action = "rubrik_mapping_delete"
	ActionRubrikSnapshot         Action = "rubrik_snapshot"
	ActionRubrikSLAAssign        Action = "rubrik_sla_assign"
	ActionRubrikRestore          Action = "rubrik_restore"

	// Tracked changes (Release E): a verification verdict became final for a
	// change receipt. See server.changesVerificationAudit.
	ActionChangeVerify Action = "change_verify"

	// Helm version tracking: a user linked a release to an upstream chart
	// source, or removed the link. ResourceKind is HelmRelease; Detail is
	// the source ref.
	ActionHelmSourceLink   Action = "helm_source_link"
	ActionHelmSourceUnlink Action = "helm_source_unlink"
	// Helm upgrade and rollback: a preview that showed a release's values and
	// manifests (helm_values_reveal), and a write, audited when it starts and
	// again with its outcome. Detail names the versions or revisions.
	ActionHelmValuesReveal Action = "helm_values_reveal"
	ActionHelmUpgrade      Action = "helm_upgrade"
	ActionHelmRollback     Action = "helm_rollback"
	// Helm install and uninstall: audited when they start and again with
	// the outcome. Detail names the chart and version (install) or the
	// revision removed (uninstall).
	ActionHelmInstall   Action = "helm_install"
	ActionHelmUninstall Action = "helm_uninstall"
	// Helm admin repositories (Settings): ResourceKind HelmRepository,
	// ResourceName the repository's name, Detail its kind and URL (and on
	// delete the links dropped). Never the username or the password.
	ActionHelmRepositoryAdd    Action = "helm_repository_add"
	ActionHelmRepositoryUpdate Action = "helm_repository_update"
	ActionHelmRepositoryDelete Action = "helm_repository_delete"

	// Step-up re-verification (passkey plan KTD5). ActionStepUp records a
	// window being opened (success), a failed re-verification (failure) or
	// a guarded action refused for want of one (denied, Detail names the
	// route). ActionStepUpEnd records the user ending a window early.
	ActionStepUp    Action = "step_up"
	ActionStepUpEnd Action = "step_up_end"

	// Passkeys (passkey plan R22). ActionPasskeyAdd records a passkey
	// registered on an account, ActionPasskeyRename a rename and
	// ActionPasskeyRemove a removal by the account's owner, and
	// ActionPasskeyRevoke an admin revoking another account's passkey (R19).
	// ResourceName is the passkey's id; Detail names it. Passkey sign-in is
	// ActionLogin with a passkey Detail.
	ActionPasskeyAdd    Action = "passkey_add"
	ActionPasskeyRename Action = "passkey_rename"
	ActionPasskeyRemove Action = "passkey_remove"
	ActionPasskeyRevoke Action = "passkey_revoke"

	// Enrollment links (passkey plan R22, KTD11). ActionEnrollmentLinkIssue
	// records an admin issuing a link (ResourceName is the account's id;
	// Detail gives the expiry); ActionEnrollmentLinkUse records a link
	// registering a passkey and signing its holder in (ResourceName is the
	// passkey's id; Detail names it). The token never appears in either.
	ActionEnrollmentLinkIssue Action = "enrollment_link_issue"
	ActionEnrollmentLinkUse   Action = "enrollment_link_use"

	// ActionAdminRecovery records a recover-admin run (passkey plan R14,
	// R22): User is system:recovery, ResourceName the target's username,
	// Detail what was issued or why it was refused. The credential never
	// appears.
	ActionAdminRecovery Action = "admin_recovery"

	// Infrastructure / cross-cutting actions
	//
	// ActionRateLimited fires when the rate-limit middleware rejects a
	// request before the handler runs. Surfaces brute-force probing in
	// the audit table — previously rate-limited requests left no trace,
	// which is what issue #276 fixes. Recorded with SourceIP populated;
	// User is empty (the 429 fires before any auth happens). The Detail
	// field carries "<METHOD> <path>: rate limited" so investigators can
	// filter by route.
	ActionRateLimited Action = "rate_limited"
)

// Result represents the outcome of an auditable operation.
type Result string

const (
	ResultSuccess Result = "success"
	ResultFailure Result = "failure"
	ResultDenied  Result = "denied"
)

// Entry is a single audit log record.
type Entry struct {
	Timestamp time.Time `json:"timestamp"`
	ClusterID string    `json:"clusterID"`
	User      string    `json:"user"`
	// SourceIP is the IP as seen after chi's RealIP middleware has applied
	// X-Forwarded-For / X-Real-IP rewriting. Behind a trusted load-balancer
	// this is the client's logical IP; without a load-balancer this equals
	// the TCP peer address. Do not use this field for access-control
	// decisions — it can be spoofed by an attacker who controls headers.
	SourceIP string `json:"sourceIP"`
	// ConnectionIP is the raw TCP socket peer address captured by
	// CaptureSocketPeer BEFORE chi's RealIP rewrote r.RemoteAddr. This is
	// the ground-truth network peer and is safe to use for access-control
	// decisions (e.g., the loopback-setup gate). Populated only in-memory
	// and in the slog output; not persisted to the audit_logs PostgreSQL
	// table in this version (follow-up: add connection_ip column to
	// migrations). See Finding #1+#8, ce-code-review 2026-05-22.
	ConnectionIP      string `json:"connectionIP,omitempty"`
	Action            Action `json:"action"`
	ResourceKind      string `json:"resourceKind,omitempty"`
	ResourceNamespace string `json:"resourceNamespace,omitempty"`
	ResourceName      string `json:"resourceName,omitempty"`
	Result            Result `json:"result"`
	Detail            string `json:"detail,omitempty"`
}

// Logger is the interface for audit logging implementations.
// Step 14 swaps SlogLogger for SQLiteLogger — no middleware changes needed.
type Logger interface {
	Log(ctx context.Context, entry Entry) error
}

// SlogLogger writes audit entries as structured JSON via slog.
// This is the initial implementation; SQLite persistence comes in Step 14.
type SlogLogger struct {
	logger *slog.Logger
}

// NewSlogLogger creates an audit logger that writes to slog.
func NewSlogLogger(logger *slog.Logger) *SlogLogger {
	return &SlogLogger{
		logger: logger.With("component", "audit"),
	}
}

// Log writes an audit entry to the structured log output.
func (l *SlogLogger) Log(_ context.Context, e Entry) error {
	args := []any{
		"timestamp", e.Timestamp,
		"clusterID", e.ClusterID,
		"user", e.User,
		"sourceIP", e.SourceIP,
		"action", e.Action,
		"resourceKind", e.ResourceKind,
		"resourceNamespace", e.ResourceNamespace,
		"resourceName", e.ResourceName,
		"result", e.Result,
		"detail", e.Detail,
	}
	if e.ConnectionIP != "" {
		args = append(args, "connectionIP", e.ConnectionIP)
	}
	l.logger.Info("audit", args...)
	return nil
}
