package policy

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/kubecenter/kubecenter/internal/k8s"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

var (
	// KyvernoClusterPolicyGVR is the GVR for Kyverno ClusterPolicy resources.
	KyvernoClusterPolicyGVR = schema.GroupVersionResource{Group: "kyverno.io", Version: "v1", Resource: "clusterpolicies"}
	// KyvernoPolicyGVR is the GVR for Kyverno Policy resources.
	KyvernoPolicyGVR = schema.GroupVersionResource{Group: "kyverno.io", Version: "v1", Resource: "policies"}
	// KyvernoValidatingPolicyGVR is the GVR for Kyverno ValidatingPolicy
	// resources, the CEL-based replacement for ClusterPolicy.
	KyvernoValidatingPolicyGVR = schema.GroupVersionResource{Group: "policies.kyverno.io", Version: "v1", Resource: "validatingpolicies"}
	// PolicyReportGVR is the GVR for PolicyReport resources.
	PolicyReportGVR = schema.GroupVersionResource{Group: "wgpolicyk8s.io", Version: "v1alpha2", Resource: "policyreports"}
	// ClusterPolicyReportGVR is the GVR for ClusterPolicyReport resources.
	ClusterPolicyReportGVR = schema.GroupVersionResource{Group: "wgpolicyk8s.io", Version: "v1alpha2", Resource: "clusterpolicyreports"}
)

// KyvernoPolicyGVRs are the Kyverno policy kinds that are listed and watched:
// the legacy ones, then their CEL-based replacements that check resources.
// Mutating, generating and deleting policies are left out: they check nothing,
// so they would only pad the score.
//
// shortcut: v1 is served from Kyverno 1.17; read v1beta1 too if older versions matter.
var KyvernoPolicyGVRs = []schema.GroupVersionResource{
	KyvernoClusterPolicyGVR,
	KyvernoPolicyGVR,
	KyvernoValidatingPolicyGVR,
	{Group: "policies.kyverno.io", Version: "v1", Resource: "namespacedvalidatingpolicies"},
	{Group: "policies.kyverno.io", Version: "v1", Resource: "imagevalidatingpolicies"},
	{Group: "policies.kyverno.io", Version: "v1", Resource: "namespacedimagevalidatingpolicies"},
}

// listKyvernoPolicies fetches Kyverno's legacy and CEL-based policies,
// returning them as normalized policy objects. A kind this Kyverno does not
// serve is skipped; any other failure fails the list.
func listKyvernoPolicies(ctx context.Context, dynClient dynamic.Interface) ([]NormalizedPolicy, error) {
	var policies []NormalizedPolicy

	for _, gvr := range KyvernoPolicyGVRs {
		var batch []NormalizedPolicy
		err := k8s.WalkInventory(ctx, dynClient.Resource(gvr).Namespace(""), metav1.ListOptions{}, func(obj *unstructured.Unstructured) {
			batch = append(batch, NormalizeKyverno(obj))
		})
		if k8s.IsResourceGone(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("listing kyverno %s: %w", gvr.Resource, err)
		}
		policies = append(policies, batch...)
	}

	return policies, nil
}

// NormalizeKyverno normalizes a policy of any kind in KyvernoPolicyGVRs.
func NormalizeKyverno(obj *unstructured.Unstructured) NormalizedPolicy {
	if obj.GroupVersionKind().Group == KyvernoValidatingPolicyGVR.Group {
		return NormalizeKyvernoCELPolicy(obj)
	}
	return NormalizeKyvernoPolicy(obj, obj.GetNamespace() == "")
}

// NormalizeKyvernoCELPolicy normalizes a policies.kyverno.io policy.
func NormalizeKyvernoCELPolicy(obj *unstructured.Unstructured) NormalizedPolicy {
	name, kind, annotations := obj.GetName(), obj.GetKind(), obj.GetAnnotations()

	// Kyverno denies when no action is set, and a policy that skips admission
	// can deny nothing.
	actions, _, _ := unstructured.NestedStringSlice(obj.Object, "spec", "validationActions")
	if len(actions) == 0 {
		actions = []string{"Deny"}
	}
	action := strings.Join(actions, ", ")
	admission, found, _ := unstructured.NestedBool(obj.Object, "spec", "evaluation", "admission", "enabled")
	blocking := slices.Contains(actions, "Deny") && (admission || !found)

	ready, _, _ := unstructured.NestedBool(obj.Object, "status", "conditionStatus", "ready")
	validations, _, _ := unstructured.NestedSlice(obj.Object, "spec", "validations")

	// These policies match plural resource names, not kinds.
	var targets []string
	rules, _, _ := unstructured.NestedSlice(obj.Object, "spec", "matchConstraints", "resourceRules")
	for _, rule := range rules {
		if m, ok := rule.(map[string]interface{}); ok {
			resources, _, _ := unstructured.NestedStringSlice(m, "resources")
			targets = append(targets, resources...)
		}
	}
	slices.Sort(targets)

	severity := annotations["policies.kyverno.io/severity"]
	if severity == "" {
		severity = defaultSeverity
	}
	title := annotations["policies.kyverno.io/title"]
	if title == "" {
		title = name
	}
	matchKey := kyvernoMatchKey(obj)
	// Kyverno reports a policy it turned into a native ValidatingAdmissionPolicy
	// under that one's name.
	if generated, _, _ := unstructured.NestedBool(obj.Object, "status", "generated"); generated && kind == "ValidatingPolicy" {
		matchKey = "vpol-" + name
	}

	return NormalizedPolicy{
		// The kind keeps it apart from a legacy policy of the same name, which
		// a cluster has both of while it migrates.
		ID:           fmt.Sprintf("kyverno:%s:%s", kind, matchKey),
		Name:         title,
		Namespace:    obj.GetNamespace(),
		Kind:         kind,
		Action:       action,
		Category:     annotations["policies.kyverno.io/category"],
		Severity:     strings.ToLower(severity),
		Description:  annotations["policies.kyverno.io/description"],
		NativeAction: action,
		Engine:       EngineKyverno,
		Blocking:     blocking,
		Ready:        ready,
		RuleCount:    len(validations),
		MatchKey:     matchKey,
		TargetKinds:  slices.Compact(targets),
	}
}

// kyvernoMatchKey is the name PolicyReport.results[].policy gives a policy:
// "namespace/name" when it is namespaced, its bare name otherwise.
func kyvernoMatchKey(obj *unstructured.Unstructured) string {
	if ns := obj.GetNamespace(); ns != "" {
		return ns + "/" + obj.GetName()
	}
	return obj.GetName()
}

func NormalizeKyvernoPolicy(obj *unstructured.Unstructured, clusterScoped bool) NormalizedPolicy {
	name := obj.GetName()
	ns := obj.GetNamespace()
	annotations := obj.GetAnnotations()

	// Extract spec fields
	action, _, _ := unstructured.NestedString(obj.Object, "spec", "validationFailureAction")
	if action == "" {
		action = "Audit"
	}
	blocking := strings.EqualFold(action, "Enforce")

	// Ready status: Kyverno 1.8+ exposes readiness via status.conditions[type=Ready].
	ready := false
	conditions, found, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
	if found {
		if c := k8s.FindCondition(k8s.ExtractConditions(conditions), "Ready"); c != nil {
			ready = strings.EqualFold(c.Status, "True")
		}
	}

	// Rule count
	rules, _, _ := unstructured.NestedSlice(obj.Object, "spec", "rules")
	ruleCount := len(rules)

	// Target kinds: Kyverno 1.8+ requires `match.any` or `match.all`, each a slice
	// of `{resources: {kinds: [...]}}` blocks. Deduped via a set.
	kindSet := make(map[string]struct{})
	collectKinds := func(items []interface{}) {
		for _, item := range items {
			m, ok := item.(map[string]interface{})
			if !ok {
				continue
			}
			if kinds, found, _ := unstructured.NestedStringSlice(m, "resources", "kinds"); found {
				for _, k := range kinds {
					kindSet[k] = struct{}{}
				}
			}
		}
	}
	for _, rule := range rules {
		ruleMap, ok := rule.(map[string]interface{})
		if !ok {
			continue
		}
		if anyList, found, _ := unstructured.NestedSlice(ruleMap, "match", "any"); found {
			collectKinds(anyList)
		}
		if allList, found, _ := unstructured.NestedSlice(ruleMap, "match", "all"); found {
			collectKinds(allList)
		}
	}
	var targetKinds []string
	for k := range kindSet {
		targetKinds = append(targetKinds, k)
	}

	// Annotations
	severity := annotations["policies.kyverno.io/severity"]
	if severity == "" {
		severity = defaultSeverity
	}
	category := annotations["policies.kyverno.io/category"]
	description := annotations["policies.kyverno.io/description"]
	title := annotations["policies.kyverno.io/title"]
	if title == "" {
		title = name
	}

	kind := "ClusterPolicy"
	id := fmt.Sprintf("kyverno::%s", name)
	if !clusterScoped {
		kind = "Policy"
		id = fmt.Sprintf("kyverno:%s/%s", ns, name)
	}

	return NormalizedPolicy{
		ID:           id,
		Name:         title,
		Namespace:    ns,
		Kind:         kind,
		Action:       action,
		Category:     category,
		Severity:     strings.ToLower(severity),
		Description:  description,
		NativeAction: action,
		Engine:       EngineKyverno,
		Blocking:     blocking,
		Ready:        ready,
		RuleCount:    ruleCount,
		MatchKey:     kyvernoMatchKey(obj),
		TargetKinds:  targetKinds,
	}
}

// listKyvernoViolations fetches PolicyReports and ClusterPolicyReports,
// extracting failed/warning results as normalized violations. Reports that are
// not served hold none; any other failure fails the list, since fewer
// violations read as a more compliant cluster.
func listKyvernoViolations(ctx context.Context, dynClient dynamic.Interface) ([]NormalizedViolation, error) {
	var violations []NormalizedViolation

	for _, gvr := range []schema.GroupVersionResource{PolicyReportGVR, ClusterPolicyReportGVR} {
		var batch []NormalizedViolation
		err := k8s.WalkInventory(ctx, dynClient.Resource(gvr).Namespace(""), metav1.ListOptions{}, func(obj *unstructured.Unstructured) {
			batch = append(batch, extractKyvernoViolations(obj)...)
		})
		if k8s.IsResourceGone(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("listing kyverno %s: %w", gvr.Resource, err)
		}
		violations = append(violations, batch...)
	}

	return violations, nil
}

func extractKyvernoViolations(report *unstructured.Unstructured) []NormalizedViolation {
	var violations []NormalizedViolation

	results, found, _ := unstructured.NestedSlice(report.Object, "results")
	if !found {
		return nil
	}

	// Modern Kyverno writes one PolicyReport per resource, with the resource
	// identified by the top-level `scope` field ({apiVersion, kind, name, namespace}).
	// Fall back to the report's own namespace for namespaced reports.
	reportKind, _, _ := unstructured.NestedString(report.Object, "scope", "kind")
	reportName, _, _ := unstructured.NestedString(report.Object, "scope", "name")
	reportNamespace, _, _ := unstructured.NestedString(report.Object, "scope", "namespace")
	if reportNamespace == "" {
		reportNamespace = report.GetNamespace()
	}

	for _, result := range results {
		resultMap, ok := result.(map[string]interface{})
		if !ok {
			continue
		}

		resultStr, _, _ := unstructured.NestedString(resultMap, "result")
		if resultStr != "fail" && resultStr != "warn" {
			continue
		}

		policyName, _, _ := unstructured.NestedString(resultMap, "policy")
		rule, _, _ := unstructured.NestedString(resultMap, "rule")
		message, _, _ := unstructured.NestedString(resultMap, "message")
		severity, _, _ := unstructured.NestedString(resultMap, "severity")
		if severity == "" {
			severity = defaultSeverity
		}

		// Kyverno writes timestamp as a nested {seconds, nanos} object.
		timestamp := ""
		if seconds, found, _ := unstructured.NestedInt64(resultMap, "timestamp", "seconds"); found {
			nanos, _, _ := unstructured.NestedInt64(resultMap, "timestamp", "nanos")
			timestamp = time.Unix(seconds, nanos).UTC().Format(time.RFC3339)
		}

		// Prefer per-result `resources[]` (legacy / ClusterPolicyReport style),
		// otherwise fall back to the report-level `scope`.
		resKind, resName, resNamespace := reportKind, reportName, reportNamespace
		if resourcesList, _, _ := unstructured.NestedSlice(resultMap, "resources"); len(resourcesList) > 0 {
			if resMap, ok := resourcesList[0].(map[string]interface{}); ok {
				if k, _, _ := unstructured.NestedString(resMap, "kind"); k != "" {
					resKind = k
				}
				if n, _, _ := unstructured.NestedString(resMap, "name"); n != "" {
					resName = n
				}
				if ns, _, _ := unstructured.NestedString(resMap, "namespace"); ns != "" {
					resNamespace = ns
				}
			}
		}

		violations = append(violations, NormalizedViolation{
			Policy:    policyName,
			Rule:      rule,
			Severity:  strings.ToLower(severity),
			Action:    resultStr,
			Message:   message,
			Namespace: resNamespace,
			Kind:      resKind,
			Name:      resName,
			Timestamp: timestamp,
			Engine:    EngineKyverno,
			Blocking:  resultStr == "fail",
		})
	}

	return violations
}
