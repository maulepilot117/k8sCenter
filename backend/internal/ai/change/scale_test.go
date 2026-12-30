package change

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/k8s"
	apps "k8s.io/api/apps/v1"
	authv1 "k8s.io/api/authorization/v1"
	autoscaling "k8s.io/api/autoscaling/v1"
	v2 "k8s.io/api/autoscaling/v2"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	ktest "k8s.io/client-go/testing"
)

func TestScalePreviewDraft(t *testing.T) {
	var d ScaleDraft
	for _, input := range []string{`{}`, `null`, `{"replicas":null}`, `{"replicas":-1}`, `{"replicas":1.2}`, `{"replicas":2147483648}`, `{"Replicas":2}`, `{"replicas":2,"replicas":0}`, `{"replicas":2,"target":"other"}`, `{"replicas":1,"yaml":"kind: Secret"}`} {
		if json.Unmarshal([]byte(input), &d) == nil {
			t.Errorf("accepted %s", input)
		}
	}
	if json.Unmarshal([]byte(`{"replicas":0}`), &d) != nil || d.Replicas != 0 {
		t.Fatal("explicit zero rejected")
	}
}

func TestScalePreview(t *testing.T) {
	const target = "apps/v1/deployments/team/web/uid1"
	for _, tc := range []string{"simple", "zero", "governed", "limit", "negative", "forged", "session", "denied get", "denied update", "replaced", "drift", "owned", "autoscaled", "unknown", "mutated"} {
		t.Run(tc, func(t *testing.T) {
			ctx := auth.ContextWithUser(t.Context(), &auth.User{ID: "human", SessionID: "session", KubernetesUsername: "alice", KubernetesGroups: []string{"team"}})
			q, _ := contract.ReadSelectors("investigate", target)
			q.ActorID, q.SessionID, q.Groups, q.ReadPrincipal = "human", "session", []string{"team"}, "alice"
			q.ClusterID, q.Generation, q.BindingID, q.PolicyRev = "staging", "gen", uuid.NewString(), 3
			q.AccessID, q.AccessRev, q.InvestigationID, q.AgentPin = uuid.NewString(), 1, uuid.NewString(), uuid.NewString()
			q.RouteID, q.RouteRev, q.Model = uuid.NewString(), 1, "model"
			q.ExpiresAt = time.Now().UTC().Add(time.Minute)
			if tc == "simple" {
				q.ExpiresAt = time.Now().UTC().Add(time.Hour)
			}
			s := Scope{OperationID: uuid.NewString(), ConversationJobID: uuid.NewString(), ConversationRevision: 1, Decision: contract.Decision{Allowed: true, Level: 2, Scope: q}}
			metadata := metav1.ObjectMeta{Name: "web", Namespace: "team", UID: "uid1", ResourceVersion: "7"}
			current := int32(1)
			dep := &apps.Deployment{ObjectMeta: metadata, Spec: apps.DeploymentSpec{Replicas: &current}}
			dep.Annotations = map[string]string{"token": "never-export"}
			scale := &autoscaling.Scale{ObjectMeta: metadata, Spec: autoscaling.ScaleSpec{Replicas: 1}}
			objects := []runtime.Object{dep}
			draft := ScaleDraft{Replicas: 2}
			var wantErr error
			switch tc {
			case "zero":
				draft.Replicas = 0
			case "negative":
				draft.Replicas = -1
				wantErr = ErrInvalid
			case "governed", "limit":
				s.Decision.Level = 3
				s.Decision.Scope.AccessID, s.Decision.Scope.AccessRev, s.Decision.Scope.AgentID = "", 0, "deployment"
				s.GrantID = uuid.NewString()
				s.Constraints = contract.WorkloadConstraints{Namespace: "team", Deployment: "web", MaxReplicas: 2}
				if tc == "limit" {
					draft.Replicas = 3
					wantErr = contract.ErrDispatchDenied
				}
			case "forged":
				s.Decision.Scope.Targets = []string{"apps/v1/deployments/team/other/uid1"}
				wantErr = contract.ErrDispatchDenied
			case "session":
				s.Decision.Scope.SessionID = "forged"
				wantErr = contract.ErrDispatchDenied
			case "denied get", "denied update":
				wantErr = contract.ErrDispatchDenied
			case "replaced":
				dep.UID = "new"
				wantErr = contract.ErrConflict
			case "drift":
				scale.ResourceVersion = "8"
				wantErr = contract.ErrConflict
			case "mutated":
				wantErr = ErrInvalid
			case "owned":
				dep.OwnerReferences = []metav1.OwnerReference{{Name: "controller"}}
			case "autoscaled":
				objects = append(objects, &v2.HorizontalPodAutoscaler{ObjectMeta: metav1.ObjectMeta{Name: "hpa", Namespace: "team"}, Spec: v2.HorizontalPodAutoscalerSpec{ScaleTargetRef: v2.CrossVersionObjectReference{APIVersion: "apps/v1", Kind: "Deployment", Name: "web"}}})
			}
			client := fake.NewClientset(objects...)
			var verbs []string
			runs := 0
			client.PrependReactor("*", "*", func(a ktest.Action) (bool, runtime.Object, error) {
				switch {
				case tc == "unknown" && a.Matches("list", "horizontalpodautoscalers"):
					return true, nil, errors.New("list denied")
				case a.Matches("create", "selfsubjectaccessreviews"):
					attr := a.(ktest.CreateAction).GetObject().(*authv1.SelfSubjectAccessReview).Spec.ResourceAttributes
					if attr.Group != "apps" || attr.Version != "v1" || attr.Name != "web" || attr.Namespace != "team" || attr.Resource != "deployments" || attr.Subresource != "scale" {
						t.Fatalf("unexpected SSAR %+v", attr)
					}
					verbs = append(verbs, attr.Verb)
					return true, &authv1.SelfSubjectAccessReview{Status: authv1.SubjectAccessReviewStatus{Allowed: tc != "denied "+attr.Verb}}, nil
				case a.GetSubresource() == "scale" && a.GetVerb() == "get":
					return true, scale.DeepCopy(), nil
				case a.GetSubresource() == "scale" && a.GetVerb() == "update":
					runs++
					update := a.(ktest.UpdateActionImpl)
					obj := update.GetObject().(*autoscaling.Scale)
					if !slices.Equal(update.GetUpdateOptions().DryRun, []string{"All"}) || obj.UID != "uid1" || obj.ResourceVersion != "7" || obj.Spec.Replicas != draft.Replicas {
						t.Fatalf("unsafe update %+v", update)
					}
					if tc == "mutated" {
						obj.Spec.Replicas++
					}
					return true, obj, nil
				case a.GetVerb() != "get" && a.GetVerb() != "list":
					t.Fatalf("persistent action %+v", a)
				}
				return false, nil, nil
			})
			planner := Planner{Clients: previewClients{typed: client, target: &k8s.TargetSchema{ClusterID: "staging", Generation: "gen"}}}
			plan, err := planner.PreviewScale(ctx, s, draft)
			if !errors.Is(err, wantErr) {
				t.Fatalf("error %v want %v", err, wantErr)
			}
			if err != nil {
				if tc != "mutated" && runs != 0 {
					t.Fatal("ran despite error")
				}
				return
			}
			advisory := tc == "owned" || tc == "autoscaled" || tc == "unknown"
			wantExpiry := q.ExpiresAt
			if tc == "simple" {
				wantExpiry = plan.CreatedAt.Add(5 * time.Minute)
			}
			if plan.Advisory != advisory || plan.ApprovalEligible != (tc == "governed") || len(plan.Items) != 1 || len(plan.Digest) != 64 || plan.ConversationJobID != s.ConversationJobID || !plan.ExpiresAt.Equal(wantExpiry) || !slices.Equal(verbs, []string{"get", "update"}) {
				t.Fatalf("bad plan %+v reviews %v", plan, verbs)
			}
			item := plan.Items[0]
			b, _ := json.Marshal(plan)
			if item.Verb != "scale" || item.Target+"/"+item.UID != target || item.ResourceVersion != "7" || item.Scale == nil || item.Scale.Current != 1 || item.Scale.Desired != draft.Replicas || strings.Contains(string(b), "never-export") || advisory != (len(item.DryRun) == 0) {
				t.Fatalf("bad item %+v", item)
			}
			if err := planner.CheckScale(ctx, s, item); err != nil {
				t.Fatal(err)
			}
			if tc == "simple" {
				// Simulate the same operation retried a minute later.
				retry := plan
				retry.ID = uuid.NewString()
				retry.Items = slices.Clone(plan.Items)
				retry.Items[0].OperationID = uuid.NewString()
				retry.CreatedAt = plan.CreatedAt.Add(time.Minute)
				retry.ExpiresAt = plan.ExpiresAt.Add(time.Minute)
				digest, err := contract.ScaleDigest(retry)
				if err != nil || digest == plan.Digest {
					t.Fatal("digest did not bind expiry")
				}
				retry.Digest = digest
				retry.ExpiresAt = plan.ExpiresAt
				if normalized, err := contract.ScaleDigest(retry); err != nil || normalized != plan.Digest {
					t.Fatal("same operation at original deadline lost identity")
				}
				retry.Items[0].ResourceVersion = "8"
				if changed, err := contract.ScaleDigest(retry); err != nil || changed == plan.Digest {
					t.Fatal("digest ignored changed resource version")
				}
			}
			if tc == "owned" {
				retry, err := planner.PreviewScale(ctx, s, draft)
				if err != nil || retry.Digest != plan.Digest {
					t.Fatal("unchanged retry lost identity")
				}
				s.ConversationJobID = uuid.NewString()
				changed, err := planner.PreviewScale(ctx, s, draft)
				if err != nil || changed.Digest == plan.Digest {
					t.Fatal("digest ignored conversation job")
				}
			}
			scale.ResourceVersion = "9"
			if !errors.Is(planner.CheckScale(ctx, s, item), contract.ErrConflict) {
				t.Fatal("accepted stale review")
			}
			if advisory && runs != 0 || !advisory && runs != 1 {
				t.Fatalf("%d dry runs", runs)
			}
		})
	}
}
