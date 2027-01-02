package accessagent

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"

	"github.com/kubecenter/kubecenter/internal/accesswire"
	rbac "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

var (
	errReadBack  = errors.New("target state not verified after update")
	groupPattern = regexp.MustCompile("^k8sc:g:[0-9a-f]{64}$")
	userPattern  = regexp.MustCompile("^k8sc:u:[0-9a-f]{64}$")
)

func safeSubjects(subjects []rbac.Subject) bool {
	if len(subjects) > accesswire.MaxNames {
		return false
	}
	for _, s := range subjects {
		if s.Kind != "Group" || s.APIGroup != rbac.GroupName || s.Namespace != "" || !groupPattern.MatchString(s.Name) {
			return false
		}
	}
	return true
}

func safeRules(rules []rbac.PolicyRule) bool {
	if len(rules) > 2 {
		return false
	}
	seen := map[string]bool{}
	for _, r := range rules {
		if !slices.Equal(r.APIGroups, []string{""}) || !slices.Equal(r.Verbs, []string{"impersonate"}) || len(r.Resources) != 1 ||
			seen[r.Resources[0]] || len(r.NonResourceURLs) != 0 || len(r.ResourceNames) == 0 || len(r.ResourceNames) > accesswire.MaxNames {
			return false
		}
		key := r.Resources[0]
		seen[key] = true
		pattern := map[string]*regexp.Regexp{"groups": groupPattern, "users": userPattern}[key]
		for _, n := range r.ResourceNames {
			if pattern == nil || !pattern.MatchString(n) {
				return false
			}
		}
	}
	return true
}

func roleRules(d *accesswire.Snapshot) []rbac.PolicyRule {
	var groups []string
	for _, b := range d.Bindings {
		groups = append(groups, b.Groups...)
	}
	slices.Sort(groups)
	var rules []rbac.PolicyRule
	add := func(resource string, names []string) {
		// An omitted or empty resourceNames field means ALL names in Kubernetes.
		if len(names) > 0 {
			rules = append(rules, rbac.PolicyRule{APIGroups: []string{""}, Verbs: []string{"impersonate"}, Resources: []string{resource}, ResourceNames: names})
		}
	}
	add("users", d.Users)
	add("groups", groups)
	return rules
}

func bindingSubjects(b accesswire.Binding) []rbac.Subject {
	var subjects []rbac.Subject
	for _, g := range b.Groups {
		subjects = append(subjects, rbac.Subject{Kind: "Group", APIGroup: rbac.GroupName, Name: g})
	}
	return subjects
}

type update func(probe bool, opt metav1.UpdateOptions) error

// Require both a valid dry run and the expected policy-specific denial.
// An unrelated denial or a server that accepts both is not evidence.
func proveGuard(write update) error {
	dry := metav1.UpdateOptions{DryRun: []string{metav1.DryRunAll}}
	if err := write(false, dry); err != nil {
		return errGuard
	}
	err := write(true, dry)
	if !(apierrors.IsForbidden(err) || apierrors.IsInvalid(err)) || !strings.Contains(err.Error(), guard+": ownership and metadata cannot change") {
		return errGuard
	}
	return nil
}

func (a *Agent) roleUpdate(ctx context.Context, o *observed, rules []rbac.PolicyRule) update {
	return func(probe bool, opt metav1.UpdateOptions) error {
		obj := o.role.DeepCopy()
		obj.Rules = rules
		if probe {
			obj.Labels[prefix+"probe"] = "test"
		}
		_, err := a.kube.RbacV1().ClusterRoles().Update(ctx, obj, opt)
		return err
	}
}

func (a *Agent) accepts(o *observed, d *accesswire.Snapshot) bool {
	if d == nil || d.Validate() != nil || d.InstallationID != a.cfg.InstallationID || d.TargetID != a.cfg.TargetID ||
		d.Generation != a.cfg.Generation || d.Marker != a.cfg.Marker || d.Revision < a.revision ||
		d.Revision == a.revision && a.digest != "" && a.digest != d.Digest || len(d.Bindings) != len(o.entries) {
		return false
	}
	for i, b := range d.Bindings {
		if b.Entry != o.entries[i] {
			return false
		}
	}
	return true
}

// Build the full set of changes before performing any mutation. Reconcile
// bindings first, so newly named groups aren't impersonable until bound.
func (a *Agent) changes(ctx context.Context, o *observed, d *accesswire.Snapshot) []update {
	var writes []update
	for i, b := range d.Bindings {
		s := o.slots[i]
		subjects := bindingSubjects(b)
		if !slices.Equal(s.subjects, subjects) {
			writes = append(writes, func(probe bool, opt metav1.UpdateOptions) error { return s.update(ctx, subjects, probe, opt) })
		}
	}
	rules := roleRules(d)
	if (len(rules) > 0 || len(o.role.Rules) > 0) && accesswire.RulesDigest(rules) != accesswire.RulesDigest(o.role.Rules) {
		writes = append(writes, a.roleUpdate(ctx, o, rules))
	}
	return writes
}

func (a *Agent) apply(ctx context.Context, o *observed, d *accesswire.Snapshot) error {
	if !a.accepts(o, d) {
		return accesswire.ErrSnapshot
	}
	a.revision, a.digest = d.Revision, d.Digest
	writes := a.changes(ctx, o, d)
	for _, write := range writes {
		if err := proveGuard(write); err != nil {
			return err
		}
	}
	for _, write := range writes {
		if err := write(false, metav1.UpdateOptions{}); err != nil {
			// A transport failure can mean the write succeeded. Never blindly
			// retry it. Inspect the target before acknowledging or reacquiring.
			break
		}
	}
	readback, err := a.observe(ctx)
	if err != nil {
		return err
	}
	if readback.guardDigest != o.guardDigest || !a.accepts(readback, d) || len(a.changes(ctx, readback, d)) != 0 {
		return errReadBack
	}
	return nil
}
