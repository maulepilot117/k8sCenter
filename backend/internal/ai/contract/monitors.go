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
	Collection      *CollectionRule     `json:"collection,omitempty"`
	Delivery        DeliveryRule        `json:"delivery,omitzero"`
}

// A nil rule preserves event-only behavior and existing delegation fingerprints.
type CollectionRule struct {
	Mode            string `json:"mode"`
	IntervalSeconds int    `json:"intervalSeconds"`
	WindowSeconds   int    `json:"windowSeconds,omitempty"`
	SampleEvery     int    `json:"sampleEvery,omitempty"`
	MaxLines        int    `json:"maxLines,omitempty"`
	MaxBytes        int    `json:"maxBytes,omitempty"`
	MaxSeconds      int    `json:"maxSeconds"`
}

// CollectionResult contains only bounded numeric observations, never log lines.
type CollectionResult struct {
	Logs     *WindowSummary `json:"logs,omitempty"`
	Replicas *int32         `json:"replicas,omitempty"`
	Ready    *int32         `json:"ready,omitempty"`
}

type MonitorWindow struct {
	ID         string
	Revision   int64
	Start, End time.Time
}

type CollectionStatus struct {
	NextAt    time.Time  `json:"nextAt"`
	WindowEnd *time.Time `json:"windowEnd,omitempty"`
	Result    string     `json:"result"`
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
	Collection                        *CollectionResult
}
