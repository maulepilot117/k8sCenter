package accessagent

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/kubecenter/kubecenter/internal/accesswire"
	admission "k8s.io/api/admissionregistration/v1"
	core "k8s.io/api/core/v1"
	rbac "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	kt "k8s.io/client-go/testing"
)

func fixture(t *testing.T) (*Agent, *fake.Clientset, *observed, *accesswire.Snapshot) {
	t.Helper()
	const marker = "00000000-0000-0000-0000-000000000001"
	cfg := Config{InstallationID: "00000000-0000-0000-0000-000000000002", TargetID: "pilot", Generation: "local", Marker: marker, Origin: "https://api", HubURL: "https://hub", ClientCert: "cert", ClientKey: "key", HubCA: "ca", Namespaces: []string{"apps"}}
	meta := func(name string) metav1.ObjectMeta {
		return metav1.ObjectMeta{Name: name, UID: types.UID(name), ResourceVersion: "5", Labels: map[string]string{prefix + "installation": cfg.InstallationID, prefix + "target": cfg.TargetID}, Annotations: map[string]string{prefix + "generation": cfg.Generation}}
	}
	fail := admission.Fail
	objs := []runtime.Object{
		&core.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-system", UID: marker}},
		&core.Namespace{ObjectMeta: meta("apps")},
		&admission.ValidatingAdmissionPolicy{ObjectMeta: meta(guard), Spec: admission.ValidatingAdmissionPolicySpec{FailurePolicy: &fail, Validations: []admission.Validation{{Expression: "true"}}}},
		&admission.ValidatingAdmissionPolicyBinding{ObjectMeta: meta(guard), Spec: admission.ValidatingAdmissionPolicyBindingSpec{PolicyName: guard, ValidationActions: []admission.ValidationAction{admission.Deny}}},
		&rbac.ClusterRole{ObjectMeta: meta(impersonator)},
		&rbac.ClusterRoleBinding{ObjectMeta: meta(impersonator), RoleRef: roleRef(impersonator), Subjects: []rbac.Subject{{Kind: "ServiceAccount", Name: "kc-request", Namespace: "kc-access"}}},
	}
	for _, name := range []string{"kc-reader", "kc-editor"} {
		m := meta(name)
		m.Annotations[prefix+"catalog"] = "v1"
		b := meta(name)
		b.Namespace = "apps"
		objs = append(objs, &rbac.ClusterRole{ObjectMeta: m, Rules: catalogRules(name)}, &rbac.RoleBinding{ObjectMeta: b, RoleRef: roleRef(name)})
	}
	cs := fake.NewSimpleClientset(objs...)
	cs.PrependReactor("update", "*", func(action kt.Action) (bool, runtime.Object, error) {
		u := action.(kt.UpdateActionImpl)
		if len(u.GetUpdateOptions().DryRun) == 0 {
			return false, nil, nil
		}
		if u.GetObject().(metav1.Object).GetLabels()[prefix+"probe"] == "test" {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{}, guard, errors.New(guard+": ownership and metadata cannot change"))
		}
		return true, u.GetObject(), nil
	})
	a, err := New(cfg, cs)
	if err != nil {
		t.Fatal(err)
	}
	o, err := a.observe(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	d := &accesswire.Snapshot{InstallationID: cfg.InstallationID, TargetID: cfg.TargetID, Generation: cfg.Generation, Marker: cfg.Marker, Revision: 1, Complete: true, Users: []string{"k8sc:u:" + strings.Repeat("a", 64)}, Bindings: []accesswire.Binding{{Entry: o.entries[0], Groups: []string{}}, {Entry: o.entries[1], Groups: []string{"k8sc:g:" + strings.Repeat("b", 64)}}}}
	d.Digest = d.ComputeDigest()
	return a, cs, o, d
}

func realWrites(cs *fake.Clientset) int {
	n := 0
	for _, act := range cs.Actions() {
		if u, ok := act.(kt.UpdateActionImpl); ok && len(u.GetUpdateOptions().DryRun) == 0 {
			n++
		}
	}
	return n
}

func TestApplyReadbackReplayAndRemoval(t *testing.T) {
	a, cs, o, d := fixture(t)
	// Simulate losing the response to the last successful write.
	cs.PrependReactor("update", "clusterroles", func(action kt.Action) (bool, runtime.Object, error) {
		u := action.(kt.UpdateActionImpl)
		if len(u.GetUpdateOptions().DryRun) > 0 {
			return false, nil, nil
		}
		if err := cs.Tracker().Update(u.GetResource(), u.GetObject(), ""); err != nil {
			t.Fatal(err)
		}
		return true, nil, context.DeadlineExceeded
	})
	ctx := t.Context()
	if err := a.apply(ctx, o, d); err != nil {
		t.Fatal(err)
	}
	if realWrites(cs) != 2 {
		t.Fatal("unexpected number of writes")
	}
	after, err := a.observe(ctx)
	if err != nil || len(after.role.Rules) != 2 || len(after.slots[1].subjects) != 1 {
		t.Fatal("missing applied names", err)
	}
	if err := a.apply(ctx, after, d); err != nil || realWrites(cs) != 2 {
		t.Fatal("replay was not idempotent", err)
	}
	d.Users = []string{}
	d.Bindings[1].Groups = []string{}
	d.Digest = d.ComputeDigest()
	if a.apply(ctx, after, d) == nil {
		t.Fatal("accepted same revision with new content")
	}
	d.Revision++
	d.Digest = d.ComputeDigest()
	if err := a.apply(ctx, after, d); err != nil {
		t.Fatal(err)
	}
	empty, err := a.observe(ctx)
	if err != nil || len(empty.role.Rules) != 0 || len(empty.slots[1].subjects) != 0 {
		t.Fatal("empty desired state must omit rules", err)
	}
}

func TestNoMutationOnMissingGuardOrIncompleteInventory(t *testing.T) {
	a, cs, o, d := fixture(t)
	cs.PrependReactor("update", "rolebindings", func(action kt.Action) (bool, runtime.Object, error) {
		return true, action.(kt.UpdateAction).GetObject(), nil
	})
	if err := a.apply(t.Context(), o, d); !errors.Is(err, errGuard) {
		t.Fatal(err)
	}
	d.Revision++
	d.Bindings[0].Entry.NamespaceUID = "replaced"
	d.Digest = d.ComputeDigest()
	if err := a.apply(t.Context(), o, d); !errors.Is(err, accesswire.ErrSnapshot) {
		t.Fatal(err)
	}
	d.Bindings = d.Bindings[1:]
	d.Digest = d.ComputeDigest()
	if err := a.apply(t.Context(), o, d); !errors.Is(err, accesswire.ErrSnapshot) {
		t.Fatal(err)
	}
	if realWrites(cs) != 0 {
		t.Fatal("wrote without approval")
	}
}

func TestObserveRejectsDrift(t *testing.T) {
	for _, drift := range []func(*rbac.ClusterRole){
		func(r *rbac.ClusterRole) { r.Labels[prefix+"target"] = "other" },
		func(r *rbac.ClusterRole) { r.Annotations["argocd.argoproj.io/tracking-id"] = "foreign" },
		func(r *rbac.ClusterRole) {
			r.Rules = []rbac.PolicyRule{{Verbs: []string{"impersonate"}, APIGroups: []string{""}, Resources: []string{"users"}}}
		},
	} {
		a, cs, o, _ := fixture(t)
		drift(o.role)
		if _, err := cs.RbacV1().ClusterRoles().Update(t.Context(), o.role, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		if _, err := a.observe(t.Context()); !errors.Is(err, errOwnership) {
			t.Fatal(err)
		}
	}
}
