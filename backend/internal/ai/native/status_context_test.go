package native

import (
	"testing"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestContextualDeploymentStatus(t *testing.T) {
	_, src := sourcePod("object")
	src.Target = "apps/v1/deployments/dev/web/uid1"
	src.Scope.Targets, src.Scope.ContextTarget = []string{src.Target}, src.Target
	src.Scope.Tools, src.Scope.Fields = []string{"deployment-status"}, []string{"status"}
	src.Scope.Until = time.Now().Add(time.Minute)
	tool := ai.NativeTools()[0]
	obj := &unstructured.Unstructured{Object: map[string]any{
		"kind": "Deployment", "apiVersion": "apps/v1", "metadata": map[string]any{"name": "web", "namespace": "dev", "uid": "uid1"},
	}}
	for _, intent := range []string{"investigate", "review-change"} {
		src.Scope.Intent = intent
		decision := contract.Decision{Allowed: true, Scope: src.Scope, Level: 2}
		for _, status := range []any{nil, map[string]any{}, map[string]any{"conditions": []any{map[string]any{"message": "private"}}}} {
			delete(obj.Object, "status")
			if status != nil {
				obj.Object["status"] = status
			}
			raw, err := statusSource(obj, src, "status")
			if err != nil {
				t.Fatal(err)
			}
			e, err := ai.ProjectTool(decision, tool, raw, 4096)
			if err != nil || !e.Incomplete || string(e.Sanitized) != `{"status":"unavailable"}` {
				t.Error("missing safe status marker", intent, err)
			}
			if _, err := ai.ProjectTool(contract.Decision{Scope: src.Scope}, tool, raw, 4096); err == nil {
				t.Fatal("accepted denied decision")
			}
		}
	}
	decision := contract.Decision{Allowed: true, Scope: src.Scope, Level: 2}
	obj.Object["status"] = map[string]any{"replicas": -1}
	bad, _ := statusSource(obj, src, "status")
	if _, err := ai.ProjectTool(decision, tool, bad, 4096); err == nil {
		t.Fatal("malformed status accepted")
	}
	delete(obj.Object, "status")
	obj.SetUID("recreated")
	bad, _ = statusSource(obj, src, "status")
	if _, err := ai.ProjectTool(decision, tool, bad, 4096); err == nil {
		t.Fatal("replacement object accepted")
	}
}
