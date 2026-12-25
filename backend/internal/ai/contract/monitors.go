package contract

import "time"

// Monitor and MonitorRun are internal encrypted records, never API bodies.
// The pinned scope contains a delegation fingerprint, not a login session.
type Monitor struct {
	ID, OwnerID, ClusterID, State string
	Revision                      int64
	Config                        MonitorConfig
	Pin                           Scope
	Strict                        bool
}

type MonitorConfig struct {
	IdentityID      string              `json:"identityId"`
	GrantID         string              `json:"grantId"`
	AssignmentID    string              `json:"assignmentId"`
	Target          string              `json:"target"`
	Source          string              `json:"source"`
	Severity        string              `json:"severity"`
	Fields          []string            `json:"fields"`
	Unattended      bool                `json:"unattended"`
	Budget          Usage               `json:"budget"`
	CooldownSeconds int                 `json:"cooldownSeconds"`
	QueueSeconds    int                 `json:"queueSeconds"`
	Maintenance     []MaintenanceWindow `json:"maintenance"`
	Audience        string              `json:"audience"`
	Destinations    []string            `json:"destinations"`
}

// MaintenanceWindow is a daily UTC half-open interval, possibly overnight.
type MaintenanceWindow struct {
	Start int `json:"startMinute"`
	End   int `json:"endMinute"`
}

type MonitorRun struct {
	MonitorID, JobID, EventID, Source string
	Revision                          int64
	ObservedAt, ExpiresAt             time.Time
	Held, Approved                    bool
	Scope                             Scope
	Prompt, Finding, Status           string
}
