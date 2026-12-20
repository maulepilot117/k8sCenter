// Package helm reads Helm releases (made by Helm 3 or Helm 4) as the
// requesting user. It decodes Helm's release Secrets itself, with every step
// bounded, rather than through Helm's storage driver, which inflates and
// decodes a release Secret anyone with write access to its namespace could
// have planted without limit. Do not swap the driver back in for reads.
//
// Nothing here returns release values, rendered manifest text, NOTES.txt or
// hook bodies: charts put Secret data and passwords in all of them. Only
// release metadata and the list of objects a release created leave this
// package.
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
}
