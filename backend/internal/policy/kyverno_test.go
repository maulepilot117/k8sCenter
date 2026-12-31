package policy

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/kubecenter/kubecenter/internal/k8s"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	apimachineryjson "k8s.io/apimachinery/pkg/util/json"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"
	"sigs.k8s.io/yaml"
)

// loadFixture reads a YAML file from testdata/kyverno and parses it into an
// unstructured.Unstructured the same way client-go does for live CRD reads:
// YAML → JSON → apimachinery's int64-preserving json.Unmarshal. Going via the
// standard library's json package instead would turn every number into a
// float64 and break unstructured.NestedInt64 lookups on timestamps etc.
func loadFixture(t *testing.T, name string) *unstructured.Unstructured {
	t.Helper()
	path := filepath.Join("testdata", "kyverno", name)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	jsonBytes, err := yaml.YAMLToJSON(raw)
	if err != nil {
		t.Fatalf("yaml→json %s: %v", name, err)
	}
	obj := &unstructured.Unstructured{}
	if err := apimachineryjson.Unmarshal(jsonBytes, &obj.Object); err != nil {
		t.Fatalf("parse fixture %s: %v", name, err)
	}
	return obj
}

func TestNormalizeKyvernoPolicy_ModernClusterPolicy(t *testing.T) {
	obj := loadFixture(t, "clusterpolicy_disallow_capabilities.yaml")
	p := NormalizeKyvernoPolicy(obj, true)

	// Ready comes from status.conditions[type=Ready, status=True]
	if !p.Ready {
		t.Errorf("expected Ready=true from conditions[type=Ready], got false")
	}

	// Name is the title annotation; MatchKey is the raw k8s resource name
	if p.Name != "Disallow Capabilities" {
		t.Errorf("Name = %q, want %q", p.Name, "Disallow Capabilities")
	}
	if p.MatchKey != "disallow-capabilities" {
		t.Errorf("MatchKey = %q, want %q", p.MatchKey, "disallow-capabilities")
	}

	// ID, kind, engine
	if p.ID != "kyverno::disallow-capabilities" {
		t.Errorf("ID = %q, want kyverno::disallow-capabilities", p.ID)
	}
	if p.Kind != "ClusterPolicy" {
		t.Errorf("Kind = %q, want ClusterPolicy", p.Kind)
	}
	if p.Engine != EngineKyverno {
		t.Errorf("Engine = %q, want kyverno", p.Engine)
	}

	// validationFailureAction: Audit → Blocking = false
	if p.Blocking {
		t.Errorf("Blocking = true for Audit-mode policy, want false")
	}

	// Target kinds collected from match.any[].resources.kinds
	if len(p.TargetKinds) != 1 || p.TargetKinds[0] != "Pod" {
		t.Errorf("TargetKinds = %v, want [Pod]", p.TargetKinds)
	}

	// Severity + category from annotations
	if p.Severity != "medium" {
		t.Errorf("Severity = %q, want medium", p.Severity)
	}
	if p.Category != "Pod Security Standards (Baseline)" {
		t.Errorf("Category = %q, want Pod Security Standards (Baseline)", p.Category)
	}

	// Rule count
	if p.RuleCount != 1 {
		t.Errorf("RuleCount = %d, want 1", p.RuleCount)
	}

	// Pre-aggregation: ViolationCount is populated later in the handler
	if p.ViolationCount != 0 {
		t.Errorf("ViolationCount = %d at normalization time, want 0", p.ViolationCount)
	}
}

func TestNormalizeKyvernoPolicy_NotReady(t *testing.T) {
	// Synthetic: a ClusterPolicy whose Ready condition is False.
	obj := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "kyverno.io/v1",
		"kind":       "ClusterPolicy",
		"metadata":   map[string]interface{}{"name": "not-ready-policy"},
		"spec": map[string]interface{}{
			"validationFailureAction": "Enforce",
			"rules": []interface{}{map[string]interface{}{
				"name": "r",
				"match": map[string]interface{}{
					"all": []interface{}{
						map[string]interface{}{
							"resources": map[string]interface{}{
								"kinds": []interface{}{"Deployment", "StatefulSet"},
							},
						},
					},
				},
			}},
		},
		"status": map[string]interface{}{
			"conditions": []interface{}{
				map[string]interface{}{"type": "Ready", "status": "False"},
			},
		},
	}}
	p := NormalizeKyvernoPolicy(obj, true)

	if p.Ready {
		t.Errorf("Ready = true for conditions[Ready=False], want false")
	}
	if !p.Blocking {
		t.Errorf("Blocking = false for Enforce-mode policy, want true")
	}

	// match.all[] should also be collected
	sort.Strings(p.TargetKinds)
	got := p.TargetKinds
	if len(got) != 2 || got[0] != "Deployment" || got[1] != "StatefulSet" {
		t.Errorf("TargetKinds = %v, want [Deployment StatefulSet]", got)
	}
}

func TestExtractKyvernoViolations_ScopeBasedResourceRef(t *testing.T) {
	obj := loadFixture(t, "policyreport_failing.yaml")
	violations := extractKyvernoViolations(obj)

	// The fixture has 5 fail results and 7 pass results.
	if len(violations) != 5 {
		t.Fatalf("extracted %d violations, want 5", len(violations))
	}

	// Every violation should carry the top-level scope (Pod cilium-envoy-dh92s
	// in kube-system) rather than empty kind/name.
	for i, v := range violations {
		if v.Kind != "Pod" {
			t.Errorf("violation[%d] Kind = %q, want Pod", i, v.Kind)
		}
		if v.Name != "cilium-envoy-dh92s" {
			t.Errorf("violation[%d] Name = %q, want cilium-envoy-dh92s", i, v.Name)
		}
		if v.Namespace != "kube-system" {
			t.Errorf("violation[%d] Namespace = %q, want kube-system", i, v.Namespace)
		}
		if v.Engine != EngineKyverno {
			t.Errorf("violation[%d] Engine = %q, want kyverno", i, v.Engine)
		}
		if !v.Blocking {
			t.Errorf("violation[%d] Blocking = false for fail result, want true", i)
		}
		// timestamp {seconds: 1775817991, nanos: 0} → RFC3339 in UTC.
		if v.Timestamp != "2026-04-10T10:46:31Z" {
			t.Errorf("violation[%d] Timestamp = %q, want 2026-04-10T10:46:31Z", i, v.Timestamp)
		}
	}

	// Policy references: confirm we see the 5 failing policies by raw k8s name
	// (the same string that would be compared against NormalizedPolicy.MatchKey).
	gotPolicies := make(map[string]bool)
	for _, v := range violations {
		gotPolicies[v.Policy] = true
	}
	wantPolicies := []string{
		"disallow-capabilities",
		"disallow-host-namespaces",
		"disallow-host-path",
		"disallow-host-ports",
		"disallow-selinux",
	}
	for _, want := range wantPolicies {
		if !gotPolicies[want] {
			t.Errorf("missing violation for policy %q", want)
		}
	}
}

func TestExtractKyvernoViolations_PassingReportYieldsNothing(t *testing.T) {
	obj := loadFixture(t, "policyreport_passing.yaml")
	violations := extractKyvernoViolations(obj)
	if len(violations) != 0 {
		t.Errorf("got %d violations from all-passing report, want 0", len(violations))
	}
}

func TestPopulateViolationCounts_JoinByMatchKey(t *testing.T) {
	// End-to-end: parse a failing report, then run the same helper the handler
	// uses to join violations to policies. Verifies MatchKey is the join glue.
	policyObj := loadFixture(t, "clusterpolicy_disallow_capabilities.yaml")
	policy := NormalizeKyvernoPolicy(policyObj, true)

	reportObj := loadFixture(t, "policyreport_failing.yaml")
	violations := extractKyvernoViolations(reportObj)

	result := populateViolationCounts([]NormalizedPolicy{policy}, violations)

	if len(result) != 1 {
		t.Fatalf("populateViolationCounts returned %d policies, want 1", len(result))
	}
	// The report has exactly one fail result for disallow-capabilities.
	if result[0].ViolationCount != 1 {
		t.Errorf("ViolationCount = %d, want 1", result[0].ViolationCount)
	}
	// Original slice must not be mutated.
	if policy.ViolationCount != 0 {
		t.Errorf("source policy mutated (ViolationCount = %d), want 0", policy.ViolationCount)
	}
}

// celPolicy is a policies.kyverno.io policy as the kyverno-policies chart
// writes it, blocking when actions name Deny.
func celPolicy(kind, ns, name string, actions ...any) *unstructured.Unstructured {
	o := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "policies.kyverno.io/v1",
		"kind":       kind,
		"metadata": map[string]any{"name": name, "annotations": map[string]any{
			"policies.kyverno.io/title":    "Disallow Capabilities",
			"policies.kyverno.io/severity": "high",
		}},
		"spec": map[string]any{
			"validationActions": actions,
			"matchConstraints": map[string]any{"resourceRules": []any{
				map[string]any{"resources": []any{"pods", "deployments"}},
				map[string]any{"resources": []any{"pods"}},
			}},
			"validations": []any{map[string]any{"expression": "true"}, map[string]any{"expression": "true"}},
		},
		"status": map[string]any{"conditionStatus": map[string]any{"ready": true}},
	}}
	if ns != "" {
		o.SetNamespace(ns)
	}
	return o
}

func TestNormalizeKyvernoCELPolicy(t *testing.T) {
	got := NormalizeKyvernoCELPolicy(celPolicy("ValidatingPolicy", "", "disallow-capabilities", "Audit"))
	want := NormalizedPolicy{
		ID: "kyverno:ValidatingPolicy:disallow-capabilities", Name: "Disallow Capabilities",
		Kind: "ValidatingPolicy", Action: "Audit", NativeAction: "Audit", Severity: "high",
		Engine: EngineKyverno, Ready: true, RuleCount: 2,
		MatchKey: "disallow-capabilities", TargetKinds: []string{"deployments", "pods"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}

	// Reports name a namespaced policy "namespace/name".
	ns := NormalizeKyvernoCELPolicy(celPolicy("NamespacedValidatingPolicy", "team-a", "local-rule", "Audit"))
	if ns.ID != "kyverno:NamespacedValidatingPolicy:team-a/local-rule" || ns.MatchKey != "team-a/local-rule" || ns.Namespace != "team-a" {
		t.Errorf("namespaced policy = %+v", ns)
	}

	// Once Kyverno generates a native policy, it reports violations under that one's name.
	native := celPolicy("ValidatingPolicy", "", "p", "Audit")
	if err := unstructured.SetNestedField(native.Object, true, "status", "generated"); err != nil {
		t.Fatal(err)
	}
	v := extractKyvernoViolations(policyReport("team-a", "report", "vpol-p"))
	if got := populateViolationCounts([]NormalizedPolicy{NormalizeKyvernoCELPolicy(native)}, v)[0].ViolationCount; got != 1 {
		t.Errorf("ViolationCount with a generated native policy = %d, want 1", got)
	}
}

func TestNormalizeKyvernoCELPolicy_Blocking(t *testing.T) {
	backgroundOnly := celPolicy("ValidatingPolicy", "", "p", "Deny")
	if err := unstructured.SetNestedField(backgroundOnly.Object, false, "spec", "evaluation", "admission", "enabled"); err != nil {
		t.Fatal(err)
	}
	unset := celPolicy("ValidatingPolicy", "", "p")
	unstructured.RemoveNestedField(unset.Object, "spec", "validationActions")

	for name, tt := range map[string]struct {
		obj    *unstructured.Unstructured
		action string
		want   bool
	}{
		"deny":                       {celPolicy("ValidatingPolicy", "", "p", "Deny", "Audit"), "Deny, Audit", true},
		"warn":                       {celPolicy("ValidatingPolicy", "", "p", "Warn"), "Warn", false},
		"no action means deny":       {unset, "Deny", true},
		"deny, but not at admission": {backgroundOnly, "Deny", false},
	} {
		if p := NormalizeKyvernoCELPolicy(tt.obj); p.Blocking != tt.want || p.Action != tt.action {
			t.Errorf("%s: action %q blocking %v, want %q %v", name, p.Action, p.Blocking, tt.action, tt.want)
		}
	}
}

// A namespaced legacy Policy is reported as "namespace/name" too, so its
// violations must count against it rather than leave it passing.
func TestNormalizeKyvernoPolicy_NamespacedMatchKey(t *testing.T) {
	p := NormalizeKyvernoPolicy(kyvernoPolicy(KyvernoPolicyGVR, "Policy", "team-a", "local-rule"), false)
	v := extractKyvernoViolations(policyReport("team-a", "report", "team-a/local-rule"))
	if got := populateViolationCounts([]NormalizedPolicy{p}, v)[0].ViolationCount; got != 1 {
		t.Errorf("ViolationCount = %d, want 1", got)
	}
}

func TestListKyvernoPolicies(t *testing.T) {
	newCluster := func() *fakeCluster {
		return newFakeCluster(nil, []runtime.Object{
			kyvernoPolicy(KyvernoClusterPolicyGVR, "ClusterPolicy", "", "legacy"),
			celPolicy("ValidatingPolicy", "", "validating", "Audit"),
			celPolicy("NamespacedValidatingPolicy", "team-a", "validating", "Audit"),
			celPolicy("ImageValidatingPolicy", "", "images", "Audit"),
			celPolicy("NamespacedImageValidatingPolicy", "team-a", "images", "Audit"),
		})
	}
	ids := func(t *testing.T, c *fakeCluster) []string {
		t.Helper()
		policies, err := listKyvernoPolicies(context.Background(), c.dyn)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, p := range policies {
			out = append(out, p.ID)
		}
		return out
	}

	want := []string{
		"kyverno::legacy",
		"kyverno:ValidatingPolicy:validating",
		"kyverno:NamespacedValidatingPolicy:team-a/validating",
		"kyverno:ImageValidatingPolicy:images",
		"kyverno:NamespacedImageValidatingPolicy:team-a/images",
	}
	if got := ids(t, newCluster()); !reflect.DeepEqual(got, want) {
		t.Errorf("ids = %v, want %v", got, want)
	}

	// Kyverno before 1.17 does not serve the new group.
	old := newCluster()
	old.dyn.PrependReactor("list", "*", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if a.GetResource().Group == "policies.kyverno.io" {
			return true, nil, apierrors.NewNotFound(a.GetResource().GroupResource(), "")
		}
		return false, nil, nil
	})
	if got := ids(t, old); !reflect.DeepEqual(got, want[:1]) {
		t.Errorf("ids on an older Kyverno = %v, want %v", got, want[:1])
	}

	// Nor will a later one serve the legacy kinds.
	recent := newCluster()
	recent.dyn.PrependReactor("list", "*", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if a.GetResource().Group == "kyverno.io" {
			return true, nil, apierrors.NewNotFound(a.GetResource().GroupResource(), "")
		}
		return false, nil, nil
	})
	if got := ids(t, recent); !reflect.DeepEqual(got, want[1:]) {
		t.Errorf("ids without the legacy kinds = %v, want %v", got, want[1:])
	}

	// A refused list is a failure, never a shorter list.
	refused := newCluster()
	refused.dyn.PrependReactor("list", "validatingpolicies", func(a k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(a.GetResource().GroupResource(), "", errors.New("no"))
	})
	if _, err := listKyvernoPolicies(context.Background(), refused.dyn); !apierrors.IsForbidden(err) {
		t.Errorf("err = %v, want forbidden", err)
	}
}

// Kyverno counts as installed when either policy group is served.
func TestDiscover_Kyverno(t *testing.T) {
	for path, body := range map[string]string{
		"/apis/kyverno.io/v1":          `{"groupVersion":"kyverno.io/v1","resources":[{"name":"clusterpolicies","kind":"ClusterPolicy"}]}`,
		"/apis/policies.kyverno.io/v1": `{"groupVersion":"policies.kyverno.io/v1","resources":[{"name":"validatingpolicies","kind":"ValidatingPolicy"}]}`,
		"/apis/other.io/v1":            `{}`,
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != path {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(body))
		}))
		d := NewDiscoverer(k8s.NewTestClientFactoryWithDynamic(kubernetes.NewForConfigOrDie(&rest.Config{Host: srv.URL}), nil), nil, slog.New(slog.DiscardHandler))
		d.Discover(context.Background())
		srv.Close()
		if got, want := d.Status().Kyverno != nil, strings.Contains(path, "kyverno"); got != want {
			t.Errorf("serving %s: kyverno detected = %v, want %v", path, got, want)
		}
	}
}

// A probe that got no answer is not an engine that is gone, and nothing is
// scored before a probe has answered.
func TestFetch_ProbeFailure(t *testing.T) {
	var failing string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case failing:
			http.Error(w, "down", http.StatusInternalServerError)
		case "/apis/policies.kyverno.io/v1":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"groupVersion":"policies.kyverno.io/v1","resources":[{"name":"validatingpolicies","kind":"ValidatingPolicy"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := newFakeCluster(nil, []runtime.Object{celPolicy("ValidatingPolicy", "", "p", "Audit")})
	factory := k8s.NewTestClientFactoryWithDynamic(kubernetes.NewForConfigOrDie(&rest.Config{Host: srv.URL}), c.dyn)
	logger := slog.New(slog.DiscardHandler)

	for _, failing = range []string{"/apis/policies.kyverno.io/v1", "/apis/templates.gatekeeper.sh/v1"} {
		h := &Handler{K8sClient: factory, Logger: logger, Discoverer: NewDiscoverer(factory, nil, logger)}
		if policies, _, err := h.fetchPoliciesAndViolations(context.Background()); err == nil {
			t.Errorf("%s down before any probe answered: got %d policies, want an error", failing, len(policies))
		}

		// The next read probes again rather than waiting for the loop. The read
		// is shared, so it must not end with the caller that started it.
		path := failing
		failing = ""
		gone, cancel := context.WithCancel(context.Background())
		cancel()
		if policies, _, err := h.fetchPoliciesAndViolations(gone); err != nil || len(policies) != 1 {
			t.Errorf("after %s recovered: %d policies, %v; want one", path, len(policies), err)
		}

		failing = path
		h.Discoverer.Discover(context.Background())
		if h.Discoverer.Status().Kyverno == nil {
			t.Errorf("%s down: kyverno dropped from the status", path)
		}
	}
}

// A Kyverno without the report kinds has no violations to list.
func TestListKyvernoViolations_ReportsNotServed(t *testing.T) {
	c := newFakeCluster(nil, nil)
	c.dyn.PrependReactor("list", "*", func(a k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewNotFound(a.GetResource().GroupResource(), "")
	})
	if v, err := listKyvernoViolations(context.Background(), c.dyn); err != nil || len(v) != 0 {
		t.Errorf("got %v, %v; want no violations and no error", v, err)
	}
}

// A local read that fails must not be scored as a cluster with fewer policies
// or violations.
func TestDoFetch_FailsClosed(t *testing.T) {
	for _, resource := range []string{"clusterpolicies", "validatingpolicies", "policyreports", "clusterpolicyreports"} {
		c := newFakeCluster(nil, []runtime.Object{celPolicy("ValidatingPolicy", "", "p", "Audit")})
		h := &Handler{Logger: slog.New(slog.DiscardHandler), Discoverer: NewDiscoverer(nil, nil, nil)}
		h.Discoverer.status = &EngineStatus{Kyverno: &EngineDetail{Available: true}}

		if data, err := h.doFetch(context.Background(), c.dyn); err != nil || len(data.policies) != 1 {
			t.Fatalf("healthy read = %+v, %v; want one policy", data, err)
		}
		h.InvalidateCache()
		c.dyn.PrependReactor("list", resource, func(a k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewForbidden(a.GetResource().GroupResource(), "", errors.New("no"))
		})
		if data, err := h.doFetch(context.Background(), c.dyn); err == nil || h.cachedData != nil {
			t.Errorf("%s refused: got %+v, cached %v; want an error and no cache", resource, data, h.cachedData)
		}
		// A nil client panics inside the fetch.
		if data, err := h.doFetch(context.Background(), nil); err == nil || h.cachedData != nil {
			t.Errorf("panicked: got %+v, cached %v; want an error and no cache", data, h.cachedData)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		healthy := newFakeCluster(nil, nil)
		if data, err := h.doFetch(ctx, healthy.dyn); err == nil || h.cachedData != nil {
			t.Errorf("out of time: got %+v, cached %v; want an error and no cache", data, h.cachedData)
		}
	}
}

func TestGatekeeperFailedWalkDoesNotPublishScore(t *testing.T) {
	for _, failure := range []string{"expired", "panic"} {
		t.Run(failure, func(t *testing.T) {
			c := newFakeCluster(nil, nil)
			h := &Handler{Logger: slog.New(slog.DiscardHandler), Discoverer: NewDiscoverer(nil, nil, nil)}
			h.Discoverer.status = &EngineStatus{Gatekeeper: &EngineDetail{Available: true}}
			h.Discoverer.gatekeeperCRDs = []*k8s.CRDInfo{{Resource: requiredLabelsGVR.Resource, Version: requiredLabelsGVR.Version, Kind: "K8sRequiredLabels"}}
			calls := 0
			c.dyn.PrependReactor("list", requiredLabelsGVR.Resource, func(k8stesting.Action) (bool, runtime.Object, error) {
				calls++
				if calls == 1 {
					page := &unstructured.UnstructuredList{}
					page.SetContinue("more")
					page.Items = []unstructured.Unstructured{{Object: map[string]any{"metadata": map[string]any{"name": "first"}}}}
					return true, page, nil
				}
				if failure == "panic" {
					panic("simulated second page failure")
				}
				return true, nil, apierrors.NewResourceExpired("snapshot gone")
			})
			if data, err := h.doFetch(t.Context(), c.dyn); calls != 2 || err == nil || data != nil || h.cachedData != nil {
				t.Fatalf("calls=%d result=%+v err=%v cached=%+v", calls, data, err, h.cachedData)
			}
		})
	}
}
