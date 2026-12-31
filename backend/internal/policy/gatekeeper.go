package policy

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/kubecenter/kubecenter/internal/k8s"
	"github.com/kubecenter/kubecenter/internal/recoverutil"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

const (
	maxConstraintCRDs   = 100
	constraintSemaphore = 5
	constraintTimeout   = 5 * time.Second
)

// constraintCRDResult holds both policies and violations extracted from a single
// constraint CRD type, allowing a single API call per CRD instead of two.
type constraintCRDResult struct {
	policies   []NormalizedPolicy
	violations []NormalizedViolation
	err        error
}

// listGatekeeperPoliciesAndViolations fetches all constraint instances in a single
// pass per CRD, extracting both normalized policies and violations from each object.
// This avoids listing the same resources twice.
func listGatekeeperPoliciesAndViolations(ctx context.Context, dynClient dynamic.Interface, constraintCRDs []*k8s.CRDInfo) ([]NormalizedPolicy, []NormalizedViolation, error) {
	crds := constraintCRDs
	if len(crds) > maxConstraintCRDs {
		return nil, nil, fmt.Errorf("gatekeeper inventory exceeds %d constraint kinds", maxConstraintCRDs)
	}

	sem := make(chan struct{}, constraintSemaphore)
	results := make(chan constraintCRDResult, len(crds))

	var wg sync.WaitGroup
	for _, crd := range crds {
		wg.Add(1)
		go func(c *k8s.CRDInfo) {
			defer wg.Done()
			// Publish exactly one outcome even if normalization panics. An
			// incomplete inventory must never be scored as compliant.
			result := constraintCRDResult{err: errFetchPanicked}
			defer func() { results <- result }()
			recoverutil.Safe(slog.Default(), "policy normalize-gatekeeper", func() {
				select {
				case sem <- struct{}{}:
					defer func() { <-sem }()
				case <-ctx.Done():
					result.err = ctx.Err()
					return
				}

				timeoutCtx, cancel := context.WithTimeout(ctx, constraintTimeout)
				defer cancel()

				gvr := schema.GroupVersionResource{
					Group:    "constraints.gatekeeper.sh",
					Version:  c.Version,
					Resource: c.Resource,
				}

				var r constraintCRDResult
				err := k8s.WalkInventory(timeoutCtx, dynClient.Resource(gvr), metav1.ListOptions{}, func(obj *unstructured.Unstructured) {
					r.policies = append(r.policies, NormalizeGatekeeperConstraint(obj, c.Kind))
					r.violations = append(r.violations, extractGatekeeperViolations(obj, c.Kind)...)
				})
				if err != nil {
					result = constraintCRDResult{err: fmt.Errorf("listing %s: %w", c.Resource, err)}
					return
				}
				result = r
			})
		}(crd)
	}

	go func() {
		wg.Wait()
		close(results)
	}()

	var allPolicies []NormalizedPolicy
	var allViolations []NormalizedViolation
	var walkErr error
	for r := range results {
		if r.err != nil {
			if walkErr == nil {
				walkErr = r.err
			}
			continue
		}
		allPolicies = append(allPolicies, r.policies...)
		allViolations = append(allViolations, r.violations...)
	}

	if walkErr != nil {
		return nil, nil, walkErr
	}
	return allPolicies, allViolations, nil
}

func NormalizeGatekeeperConstraint(obj *unstructured.Unstructured, constraintKind string) NormalizedPolicy {
	name := obj.GetName()
	annotations := obj.GetAnnotations()

	// Enforcement action
	action, _, _ := unstructured.NestedString(obj.Object, "spec", "enforcementAction")
	if action == "" {
		action = "deny" // Gatekeeper default
	}
	blocking := strings.EqualFold(action, "deny")

	// Target kinds from spec.match.kinds
	var targetKinds []string
	matchKinds, found, _ := unstructured.NestedSlice(obj.Object, "spec", "match", "kinds")
	if found {
		for _, mk := range matchKinds {
			mkMap, ok := mk.(map[string]interface{})
			if !ok {
				continue
			}
			kinds, found, _ := unstructured.NestedStringSlice(mkMap, "kinds")
			if found {
				targetKinds = append(targetKinds, kinds...)
			}
		}
	}

	// Annotations
	title := annotations["metadata.gatekeeper.sh/title"]
	if title == "" {
		title = name
	}
	description := annotations["description"]
	severity := annotations["metadata.gatekeeper.sh/severity"]
	if severity == "" {
		severity = defaultSeverity
	}
	category := annotations["metadata.gatekeeper.sh/category"]

	return NormalizedPolicy{
		ID:           fmt.Sprintf("gatekeeper::%s/%s", constraintKind, name),
		Name:         title,
		Kind:         constraintKind,
		Action:       action,
		Category:     category,
		Severity:     strings.ToLower(severity),
		Description:  description,
		NativeAction: action,
		Engine:       EngineGatekeeper,
		Blocking:     blocking,
		Ready:        true, // Gatekeeper constraints are ready once created
		// Violations reference policies via "{ConstraintKind}/{name}" — see
		// extractGatekeeperViolations below, which writes the same shape.
		// ViolationCount is populated post-RBAC-filter in the handler so it
		// reflects only violations the requesting user can see.
		MatchKey:    fmt.Sprintf("%s/%s", constraintKind, name),
		TargetKinds: targetKinds,
	}
}

func extractGatekeeperViolations(obj *unstructured.Unstructured, constraintKind string) []NormalizedViolation {
	var violations []NormalizedViolation

	constraintName := obj.GetName()
	action, _, _ := unstructured.NestedString(obj.Object, "spec", "enforcementAction")
	if action == "" {
		action = "deny"
	}
	blocking := strings.EqualFold(action, "deny")

	severity := obj.GetAnnotations()["metadata.gatekeeper.sh/severity"]
	if severity == "" {
		severity = defaultSeverity
	}

	statusViolations, found, _ := unstructured.NestedSlice(obj.Object, "status", "violations")
	if !found {
		return nil
	}

	for _, v := range statusViolations {
		vMap, ok := v.(map[string]interface{})
		if !ok {
			continue
		}

		kind, _, _ := unstructured.NestedString(vMap, "kind")
		name, _, _ := unstructured.NestedString(vMap, "name")
		namespace, _, _ := unstructured.NestedString(vMap, "namespace")
		message, _, _ := unstructured.NestedString(vMap, "message")

		violations = append(violations, NormalizedViolation{
			Policy:    fmt.Sprintf("%s/%s", constraintKind, constraintName),
			Severity:  strings.ToLower(severity),
			Action:    action,
			Message:   message,
			Namespace: namespace,
			Kind:      kind,
			Name:      name,
			Engine:    EngineGatekeeper,
			Blocking:  blocking,
		})
	}

	return violations
}
