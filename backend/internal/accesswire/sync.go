// Package accesswire defines the only messages exchanged between an enrolled
// target and its hub. A snapshot names fixed slots, never arbitrary manifests.
package accesswire

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"time"

	rbacv1 "k8s.io/api/rbac/v1"
)

const (
	RequestSA     = "system:serviceaccount:kc-access:kc-request"
	MaxEntries    = 512
	MaxNames      = 256
	MaxMessage    = 2 << 20
	StatusPending = "pending"
	StatusBlocked = "blocked"
	StatusReady   = "ready"
)

type SyncRequest struct {
	InstallationID  string    `json:"installationId"`
	TargetID        string    `json:"targetId"`
	Generation      string    `json:"generation"`
	Marker          string    `json:"marker"`
	Origin          string    `json:"origin"`
	RequestSA       string    `json:"requestSA"`
	Token           string    `json:"token,omitempty"`
	TokenExpiresAt  time.Time `json:"tokenExpiresAt,omitzero"`
	Status          string    `json:"status"`
	GuardDigest     string    `json:"guardDigest"`
	Catalog         []Entry   `json:"catalog"`
	AppliedRevision int64     `json:"appliedRevision"`
	AppliedDigest   string    `json:"appliedDigest,omitempty"`
	LeaseID         string    `json:"leaseId,omitempty"`
}

type SyncResponse struct {
	Desired    *Snapshot `json:"desired,omitempty"`
	RenewToken bool      `json:"renewToken"`
	LeaseID    string    `json:"leaseId,omitempty"`
}

type Entry struct {
	Namespace    string `json:"namespace"`
	NamespaceUID string `json:"namespaceUid"`
	Role         string `json:"role"`
	RoleUID      string `json:"roleUid"`
	RulesDigest  string `json:"rulesDigest"`
	BindingName  string `json:"bindingName"`
	BindingUID   string `json:"bindingUid"`
}
type Binding struct {
	Entry  Entry    `json:"entry"`
	Groups []string `json:"groups"`
}
type Snapshot struct {
	InstallationID string    `json:"installationId"`
	TargetID       string    `json:"targetId"`
	Generation     string    `json:"generation"`
	Marker         string    `json:"marker"`
	Revision       int64     `json:"revision"`
	Complete       bool      `json:"complete"`
	Users          []string  `json:"users"`
	Bindings       []Binding `json:"bindings"`
	Digest         string    `json:"digest,omitempty"`
}

func digest(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}
func RulesDigest(rules []rbacv1.PolicyRule) string { return digest(rules) }
func GuardDigest(role, binding, policy, policyBinding string) string {
	return digest([]string{role, binding, policy, policyBinding})
}

func CatalogDigest(entries []Entry) string {
	sorted := slices.Clone(entries)
	slices.SortFunc(sorted, func(a, b Entry) int {
		return cmp.Or(cmp.Compare(a.Namespace, b.Namespace), cmp.Compare(a.Role, b.Role))
	})
	return digest(sorted)
}
func (s Snapshot) ComputeDigest() string {
	s.Digest = ""
	return digest(s)
}

var (
	userName    = regexp.MustCompile("^k8sc:u:[a-f0-9]{64}$")
	groupName   = regexp.MustCompile("^k8sc:g:[a-f0-9]{64}$")
	hexDigest   = regexp.MustCompile("^[a-f0-9]{64}$")
	ErrSnapshot = errors.New("incomplete or invalid access snapshot")
)

func validNames(names []string, re *regexp.Regexp) bool {
	if len(names) > MaxNames {
		return false
	}
	for i, n := range names {
		if !re.MatchString(n) || i > 0 && n <= names[i-1] {
			return false
		}
	}
	return true
}

func (s Snapshot) Validate() error {
	if !s.Complete || s.InstallationID == "" || s.TargetID == "" || s.Generation == "" || s.Marker == "" ||
		s.Revision < 0 || len(s.Bindings) == 0 || len(s.Bindings) > MaxEntries || s.Users == nil || !validNames(s.Users, userName) ||
		s.Digest == "" || s.Digest != s.ComputeDigest() {
		return ErrSnapshot
	}
	groups := make(map[string]bool)
	var prev Entry
	for i, b := range s.Bindings {
		e := b.Entry
		if i > 0 && (prev.Namespace > e.Namespace || prev.Namespace == e.Namespace && prev.Role >= e.Role) ||
			e.Namespace == "" || e.NamespaceUID == "" || e.Role != "kc-reader" && e.Role != "kc-editor" ||
			e.BindingName != e.Role || e.RoleUID == "" || e.BindingUID == "" || !hexDigest.MatchString(e.RulesDigest) ||
			b.Groups == nil || !validNames(b.Groups, groupName) {
			return ErrSnapshot
		}
		prev = e
		for _, g := range b.Groups {
			if groups[g] {
				return ErrSnapshot
			}
			groups[g] = true
		}
		if len(groups) > MaxNames {
			return ErrSnapshot
		}
	}
	return nil
}
