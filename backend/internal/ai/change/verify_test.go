package change

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/changes"
	"github.com/kubecenter/kubecenter/internal/k8s"
	"github.com/kubecenter/kubecenter/internal/store"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	ktest "k8s.io/client-go/testing"
)

func TestAIVerifyRollout(t *testing.T) {
	for _, tc := range []struct {
		name, dep, svc string
		reads          int
	}{
		{"ready", "healthy", "healthy", 2},
		{"updated object", "healthy", "healthy", 2},
		{"replica failure", "failed", "healthy", 2},
		{"stale failure", "progressing", "healthy", 2},
		{"deadline exceeded", "failed", "healthy", 2},
		{"not updated", "progressing", "healthy", 2},
		{"old replicas", "progressing", "healthy", 2},
		{"unavailable", "progressing", "healthy", 2},
		{"no generation", "unknown", "healthy", 2},
		{"invalid observed generation", "unknown", "healthy", 2},
		{"removed", "drifted", "healthy", 2},
		{"replacement", "drifted", "healthy", 2},
		{"changed replicas", "drifted", "healthy", 2},
		{"changed service", "healthy", "drifted", 2},
		{"permission lost", "unknown", "healthy", 2},
		{"no status grant", "unknown", "healthy", 1},
		{"missing receipt", "uncertain", "healthy", 1},
		{"foreign receipt", "uncertain", "healthy", 1},
		{"other receipt", "uncertain", "healthy", 1},
		{"changed digest", "uncertain", "healthy", 1},
		{"missing uid", "uncertain", "healthy", 1},
		{"partial", "healthy", "failed", 1},
		{"stopped", "drifted", "skipped", 0},
		{"interrupted", "uncertain", "skipped", 0},
		{"expired", "", "", 0}, {"revoked", "", "", 0}, {"wrong session", "", "", 0},
		{"changed cluster", "", "", 0}, {"revoked while reading", "", "", 1},
		{"mismatched operation", "", "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, dep, svc := constraintExample(t)
			u := &auth.User{ID: "human", SessionID: "session", KubernetesUsername: "alice", KubernetesGroups: []string{"team"}}
			ctx := auth.ContextWithUser(t.Context(), u)
			q := contract.Scope{ActorID: u.ID, SessionID: u.SessionID, Groups: u.KubernetesGroups, ClusterID: "staging", Generation: "gen", AgentID: "deployment", Namespaces: []string{"team"}, Targets: []string{"apps/v1/deployments/team/web/absent", "core/v1/services/team/entry/absent"}, ExpiresAt: time.Now().Add(time.Hour)}
			if tc.name != "no status grant" {
				q.Fields = []string{"status"}
			}
			f := &approvalFixture{scope: Scope{Decision: contract.Decision{Allowed: true, Level: 3, Scope: q}, Constraints: c}, receipts: make(map[uuid.UUID]*store.ChangeReceipt)}
			f.plan = Plan{ID: uuid.NewString(), Revision: 1, Initiator: u.ID, Scope: q, ApprovalEligible: true, ExpiresAt: q.ExpiresAt}
			f.op = contract.Operation{ID: uuid.NewString(), PlanID: f.plan.ID, ClusterID: q.ClusterID, Generation: q.Generation}
			for i, o := range []*unstructured.Unstructured{dep, svc} {
				id := uuid.New()
				req, err := o.MarshalJSON()
				if err != nil {
					t.Fatal(err)
				}
				dry, err := reviewBytes(o)
				if err != nil {
					t.Fatal(err)
				}
				f.plan.Items = append(f.plan.Items, Item{OperationID: id.String(), Target: strings.TrimSuffix(q.Targets[i], "/absent"), Verb: "create", ExpectedAbsence: true, Request: req, DryRun: dry})
				o.SetUID("private-uid")
				o.SetGeneration(3)
				gvr := approvalResource(o)
				f.op.Items = append(f.op.Items, contract.OperationItem{OperationID: id.String(), ReceiptID: id.String(), UID: string(o.GetUID()), Status: "succeeded"})
				f.receipts[id] = &store.ChangeReceipt{ID: id, OwnerID: u.ID, ClusterID: q.ClusterID, ClusterGeneration: q.Generation, ContentDigest: fmt.Sprintf("sha256:%x", sha256.Sum256(req)), DocumentCount: 1, State: store.ReceiptApplied,
					Objects: []store.ReceiptObject{{Group: gvr.Group, Version: gvr.Version, Resource: gvr.Resource, Kind: o.GetKind(), Namespace: o.GetNamespace(), Name: o.GetName(), UID: string(o.GetUID()), Action: changes.ActionCreated}}}
			}
			target := &k8s.TargetSchema{ClusterID: q.ClusterID, Generation: q.Generation}
			status := map[string]any{"observedGeneration": int64(3), "replicas": int64(2), "availableReplicas": int64(2), "updatedReplicas": int64(2)}
			dep.Object["status"] = status
			first := uuid.MustParse(f.op.Items[0].OperationID)
			switch tc.name {
			case "updated object":
				item := &f.plan.Items[0]
				request := dep.DeepCopy()
				delete(request.Object, "status")
				request.SetGeneration(0)
				request.SetResourceVersion("7")
				item.Verb, item.ExpectedAbsence, item.UID, item.ResourceVersion = "update", false, string(request.GetUID()), request.GetResourceVersion()
				var err error
				if item.Request, err = request.MarshalJSON(); err != nil {
					t.Fatal(err)
				}
				f.receipts[first].ContentDigest = fmt.Sprintf("sha256:%x", sha256.Sum256(item.Request))
				f.receipts[first].Objects[0].Action = changes.ActionConfigured
				q.Targets[0] = item.Target + "/" + item.UID
				dep.SetResourceVersion("9")
			case "replica failure":
				status["conditions"] = []any{map[string]any{"type": "ReplicaFailure", "status": "True", "reason": "FailedCreate"}}
			case "stale failure", "deadline exceeded":
				if tc.name == "stale failure" {
					status["observedGeneration"] = int64(2)
				}
				status["conditions"] = []any{map[string]any{"type": "Progressing", "status": "False", "reason": "ProgressDeadlineExceeded", "message": "private-message"}}
			case "not updated":
				status["updatedReplicas"] = int64(1)
			case "old replicas":
				status["replicas"] = int64(3)
			case "unavailable":
				delete(status, "availableReplicas")
			case "no generation":
				dep.SetGeneration(0)
			case "invalid observed generation":
				status["observedGeneration"] = int64(4)
			case "removed":
				dep.SetName("different")
			case "replacement":
				dep.SetUID("different")
			case "changed replicas":
				dep.Object["spec"].(map[string]any)["replicas"] = int64(1)
			case "changed service":
				svc.Object["spec"].(map[string]any)["type"] = "NodePort"
			case "missing receipt":
				delete(f.receipts, first)
			case "foreign receipt":
				f.receipts[first].OwnerID = "other"
			case "other receipt":
				f.op.Items[0].ReceiptID = uuid.NewString()
			case "changed digest":
				f.receipts[first].ContentDigest = "wrong"
			case "missing uid":
				f.op.Items[0].UID = ""
			case "partial":
				f.op.Items[1].Status = "failed"
			case "stopped":
				f.op.Items[0].Status = "diverged"
				f.op.Items[1].Status = "skipped"
			case "interrupted":
				f.op.Items[0].Status = "uncertain"
				f.op.Items[1].Status = "skipped"
			case "expired":
				f.expired = true
			case "revoked":
				f.revoked.Store(true)
			case "wrong session":
				u.SessionID = "another"
			case "changed cluster":
				target.Generation = "other"
			case "mismatched operation":
				f.op.Items[1].OperationID = uuid.NewString()
			}
			dyn := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), dep, svc)
			dyn.PrependReactor("get", "deployments", func(ktest.Action) (bool, runtime.Object, error) {
				if tc.name == "permission lost" {
					return true, nil, errors.New("private-error")
				}
				if tc.name == "revoked while reading" {
					f.revoked.Store(true)
				}
				return false, nil, nil
			})
			e := &Executor{Clients: previewClients{dyn, nil, target}, Policy: f, Store: f, Changes: f, ClusterID: q.ClusterID}
			got, err := e.VerifyRollout(ctx, u, f.op.ID)
			if len(dyn.Actions()) != tc.reads {
				t.Fatalf("wanted %d reads, got %v", tc.reads, dyn.Actions())
			}
			for _, a := range dyn.Actions() {
				if a.GetVerb() != "get" || a.GetNamespace() != "team" {
					t.Fatal("unexpected action", a)
				}
			}
			if tc.dep == "" {
				if err == nil || len(got.Items) != 0 {
					t.Fatalf("unexpected verification: %+v %v", got, err)
				}
				return
			}
			if err != nil || got.OperationID != f.op.ID || len(got.Items) != 2 {
				t.Fatalf("%+v %v", got, err)
			}
			for i, want := range []string{tc.dep, tc.svc} {
				item := got.Items[i]
				if item.OperationID != f.op.Items[i].OperationID || item.Status != want {
					t.Errorf("item %d: %+v, want %s", i, item, want)
				}
				if (i == 1 || want == "drifted" || want == "uncertain" || want == "unknown") && (item.Generation != nil || item.ObservedGeneration != nil || item.AvailableReplicas != nil || item.DesiredReplicas != nil) {
					t.Errorf("leaked generation: %+v", item)
				}
			}
			b, err := json.Marshal(got)
			if err != nil || strings.Contains(string(b), "private-") {
				t.Fatalf("unsafe snapshot %s %v", b, err)
			}
			if tc.name == "ready" && (!strings.Contains(string(b), `"observedGeneration":3`) || !strings.Contains(string(b), `"desiredReplicas":2`)) {
				t.Fatal(string(b))
			}
			if tc.name == "unavailable" && !strings.Contains(string(b), `"availableReplicas":0`) {
				t.Fatal(string(b))
			}
		})
	}
}
