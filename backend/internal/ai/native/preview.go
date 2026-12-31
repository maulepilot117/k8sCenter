package native

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/diagnostics"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
)

// PreviewDependencies reuses the bounded controller walk for the human
// preview. Only aggregate counts leave this function. The caller supplies
// the same impersonated client and version-pinned Deployment used for the diff.
func PreviewDependencies(ctx context.Context, d contract.Decision, dyn dynamic.Interface, root *unstructured.Unstructured) string {
	s := d.Scope
	if !d.Allowed || d.Level < 2 || s.AgentID != "deployment" || !s.ExpiresAt.After(time.Now()) ||
		!slices.Contains(s.Tools, "dependency-graph") || !slices.Contains(s.Fields, "graph") ||
		!slices.Contains(s.Namespaces, root.GetNamespace()) || root.GetKind() != "Deployment" ||
		!slices.Contains(s.Targets, "apps/v1/deployments/"+root.GetNamespace()+"/"+root.GetName()+"/"+string(root.GetUID())) {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	target := &diagnostics.DiagnosticTarget{Namespace: root.GetNamespace(), Name: root.GetName(), Kind: "Deployment"}
	src := ai.Source{Scope: s}
	n, err := graphChildren(ctx, dyn, root, &src, target)
	if err != nil && ctx.Err() == nil {
		return ""
	}
	result := fmt.Sprintf("Verified controller links: %d. Coverage is partial and pins can be stale.", n)
	if src.Truncated || ctx.Err() != nil {
		return result + " Discovery was truncated."
	}
	for _, limitation := range target.Limitations {
		if limitation.Reason == diagnostics.ReasonPermissionDenied {
			return result + " Some reads were denied."
		}
	}
	return result
}
