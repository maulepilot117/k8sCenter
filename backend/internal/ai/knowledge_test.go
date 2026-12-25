package ai

import (
	"context"
	"testing"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/ai/knowledge"
	"github.com/kubecenter/kubecenter/internal/auth"
)

func TestAIKnowledgePrincipal(t *testing.T) {
	u := &auth.User{ID: "owner", SessionID: "session", KubernetesUsername: "reader", KubernetesGroups: []string{"oncall"}}
	i := &Investigations{Session: func(context.Context, string, string) (*auth.User, time.Time, error) {
		return u, time.Now().Add(time.Minute), nil
	}}
	stale := *u
	stale.KubernetesGroups = []string{"admin"}
	if _, _, _, err := i.Principal(t.Context(), &stale, "local"); err == nil {
		t.Fatal("accepted an obsolete group set")
	}
	if i.SafeContent("Authorization: Bearer abc") {
		t.Fatal("accepted credential")
	}
}

func TestAIKnowledgeExportScope(t *testing.T) {
	q := contract.Scope{ClusterID: "local", Generation: "local", BindingID: "b", RouteID: "gateway", RouteRev: 2, Model: "review", AgentID: "sre", AgentRev: 1, Profile: "balanced", PolicyRev: 3, Targets: []string{"apps/v1/deployments/dev/web/uid"}, Fields: []string{"memory", "status"}}
	m := knowledge.Memory{ClusterID: "local", Generation: "local", BindingID: "b", Sources: []knowledge.Source{{Scope: q}}}
	if !canUseMemory(m, q) {
		t.Fatal("matching export scope denied")
	}
	for _, mutate := range []func(*contract.Scope){
		func(s *contract.Scope) { s.Targets = nil }, func(s *contract.Scope) { s.Fields = []string{"status"} },
		func(s *contract.Scope) { s.RouteRev++ }, func(s *contract.Scope) { s.Model = "other" },
		func(s *contract.Scope) { s.PolicyRev++ }, func(s *contract.Scope) { s.BindingID = "new" },
	} {
		changed := q
		mutate(&changed)
		if canUseMemory(m, changed) {
			t.Fatal("memory export escaped source scope")
		}
	}
}
