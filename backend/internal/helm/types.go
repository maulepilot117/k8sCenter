// Package helm reads Helm releases (made by Helm 3 or Helm 4) as the
// requesting user. It decodes Helm's release Secrets itself, with every step
// bounded, rather than through Helm's storage driver, which inflates and
// decodes a release Secret anyone with write access to its namespace could
// have planted without limit. Do not swap the driver back in for reads.
//
// The read path returns no release values, rendered manifest text, NOTES.txt
// or hook bodies: charts put Secret data and passwords in all of them. Only
// release metadata and the list of objects a release created leave it. The
// step-up preview handlers in upgrade.go and rollback.go are the only place
// values and manifests leave the backend, and they mask Secret data first.
package helm

import (
	"errors"
	"time"
)

// ErrReleaseNotFound is returned when no revision of the release exists.
var ErrReleaseNotFound = errors.New("helm release not found")

// ReleaseSummary is one release at its latest revision.
type ReleaseSummary struct {
	Name         string    `json:"name"`
	Namespace    string    `json:"namespace"`
	Revision     int       `json:"revision"`
	Status       string    `json:"status"`
	Chart        string    `json:"chart"`
	ChartVersion string    `json:"chartVersion"`
	AppVersion   string    `json:"appVersion"`
	Icon         string    `json:"icon,omitempty"`
	ApplyMethod  string    `json:"applyMethod,omitempty"` // "ssa", "csa", or empty when unknown
	Updated      time.Time `json:"updated"`
	Match        MatchMeta `json:"-"` // chart metadata used to find the upstream source; never sent to clients
	// Tracking is the release's upstream source and last version check; nil
	// when there is no database or the release cannot be tracked.
	Tracking *TrackingView `json:"tracking,omitempty"`
}

// TrackingView is what a client sees of a release's version tracking.
type TrackingView struct {
	Source *SourceView `json:"source,omitempty"`
	// Status is the last check's outcome, or "pending" before the first.
	Status string `json:"status"`
	Latest string `json:"latest,omitempty"`
	// UpdateAvailable is true only when Latest and the deployed version are
	// both semantic versions (Comparable) and Latest is newer.
	UpdateAvailable bool        `json:"updateAvailable"`
	Comparable      bool        `json:"comparable"`
	CheckedAt       *time.Time  `json:"checkedAt,omitempty"`
	LastSeen        time.Time   `json:"lastSeen"`
	Candidates      []Candidate `json:"candidates,omitempty"`
}

// SourceView is the source a release is linked to.
type SourceView struct {
	Kind   SourceKind `json:"kind"`
	Ref    string     `json:"ref"`
	Method LinkMethod `json:"method"`
}

// MatchMeta is the chart metadata a source match reads.
type MatchMeta struct {
	Home        string   `json:"home,omitempty"`
	Sources     []string `json:"sources,omitempty"`
	Maintainers []string `json:"maintainers,omitempty"` // names
}

// Revision is one entry of a release's history.
type Revision struct {
	Revision     int       `json:"revision"`
	Status       string    `json:"status"`
	ChartVersion string    `json:"chartVersion"`
	AppVersion   string    `json:"appVersion"`
	Description  string    `json:"description"`
	Updated      time.Time `json:"updated"`
}

// ResourceRef names one object a release created.
type ResourceRef struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Namespace  string `json:"namespace,omitempty"`
	Name       string `json:"name"`
}

// ReleaseDetail is a release at its latest revision, with its history and
// the objects it created.
type ReleaseDetail struct {
	ReleaseSummary
	FirstDeployed  *time.Time    `json:"firstDeployed,omitempty"` // nil when unknown
	Description    string        `json:"description"`
	History        []Revision    `json:"history"` // newest first
	Resources      []ResourceRef `json:"resources"`
	ResourcesError string        `json:"resourcesError,omitempty"`
	// ManagedBy names the GitOps tool (or k8sCenter itself) that owns the
	// release, which would undo a change made here; nil when none does.
	ManagedBy *ManagedBy `json:"managedBy,omitempty"`
	// LastWrite is the latest upgrade or rollback started here, while it is
	// kept; nil when there is none.
	LastWrite *LastWrite `json:"lastWrite,omitempty"`
	// UnreadableRevisions counts history entries too large or damaged to decode.
	UnreadableRevisions int `json:"-"`
}

// ManagedBy identifies what manages a release. Tool is "flux", "argocd" or
// "k8scenter".
type ManagedBy struct {
	Tool      string `json:"tool"`
	Namespace string `json:"namespace,omitempty"`
	Name      string `json:"name,omitempty"`
}
