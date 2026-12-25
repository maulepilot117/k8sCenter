package change

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/changes"
	"github.com/kubecenter/kubecenter/internal/k8s"
	"github.com/kubecenter/kubecenter/internal/store"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

type admissionClients struct {
	previewClients
	config *rest.Config
}

func (c admissionClients) RESTConfigForCluster(ctx context.Context, id, username string, groups []string) (*rest.Config, error) {
	if _, err := c.DynamicClientForCluster(ctx, id, username, groups); err != nil {
		return nil, err
	}
	return rest.CopyConfig(c.config), nil
}

// Use only embedded kind credentials. Never load ambient config, execute
// credential plugins or proxy these requests to a different host.
func admissionConfig(t *testing.T, path string) (string, *rest.Config) {
	t.Helper()
	if path == "" {
		t.Fatal("an explicit disposable kind kubeconfig path is required")
	}
	raw, err := clientcmd.LoadFromFile(path)
	if err != nil {
		t.Fatal(err)
	}
	name := raw.CurrentContext
	ctx, cluster, user := raw.Contexts[name], raw.Clusters[name], raw.AuthInfos[name]
	disposable := strings.HasPrefix(name, "kind-byoai19-") || strings.HasPrefix(name, "kind-byoai20-") || strings.HasPrefix(name, "kind-byoai21-")
	if !disposable || ctx == nil || ctx.Cluster != name || ctx.AuthInfo != name ||
		cluster == nil || user == nil || len(cluster.CertificateAuthorityData) == 0 ||
		len(user.ClientCertificateData) == 0 || len(user.ClientKeyData) == 0 {
		t.Fatal("expected a disposable BYOAI kind context with embedded certificates")
	}
	u, err := url.Parse(cluster.Server)
	if err != nil || u.Scheme != "https" || u.Hostname() != "127.0.0.1" || u.Port() == "" || u.User != nil ||
		u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		t.Fatal("expected a local kind API server")
	}
	return name, &rest.Config{
		Host: cluster.Server, Timeout: 5 * time.Second,
		TLSClientConfig: rest.TLSClientConfig{CAData: cluster.CertificateAuthorityData, CertData: user.ClientCertificateData, KeyData: user.ClientKeyData},
		Proxy:           func(*http.Request) (*url.URL, error) { return nil, nil },
	}
}

func admissionClient(t *testing.T, cfg *rest.Config, userIdentity *auth.User) (kubernetes.Interface, admissionClients) {
	t.Helper()
	httpClient := func(config *rest.Config) *http.Client {
		client, err := rest.HTTPClientFor(config)
		if err != nil {
			t.Fatal(err)
		}
		client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		return client
	}
	admin, err := kubernetes.NewForConfigAndClient(cfg, httpClient(cfg))
	if err != nil {
		t.Fatal(err)
	}
	cfg = rest.CopyConfig(cfg)
	cfg.Impersonate = rest.ImpersonationConfig{UserName: userIdentity.KubernetesUsername, Groups: userIdentity.KubernetesGroups}
	client := httpClient(cfg)
	typed, err := kubernetes.NewForConfigAndClient(cfg, client)
	if err != nil {
		t.Fatal(err)
	}
	dyn, err := dynamic.NewForConfigAndClient(cfg, client)
	if err != nil {
		t.Fatal(err)
	}
	return admin, admissionClients{previewClients{typed: typed, dyn: dyn}, cfg}
}

func TestAIRealAdmission(t *testing.T) {
	path := os.Getenv("KUBECENTER_AI_TEST_KUBECONFIG")
	if path == "" {
		t.Skip("set KUBECENTER_AI_TEST_KUBECONFIG to a disposable BYOAI kind kubeconfig")
	}
	name, cfg := admissionConfig(t, path)
	if strings.HasPrefix(name, "kind-byoai21-") {
		launchContextPair(t, name, cfg)
	}
	runRealAdmission(t, cfg)
}

func runRealAdmission(t *testing.T, cfg *rest.Config) {
	user := &auth.User{ID: "human", Username: "alice", SessionID: "session", KubernetesUsername: "alice", KubernetesGroups: []string{"team"}}
	admin, clients := admissionClient(t, cfg, user)
	ctx, cancel := context.WithTimeout(auth.ContextWithUser(t.Context(), user), 45*time.Second)
	defer cancel()
	var receipts *changes.Service
	if dsn := os.Getenv("KUBECENTER_TEST_DATABASE_URL"); dsn != "" {
		// store.New runs migrations. Only allow the dedicated local test DB.
		u, err := url.Parse(dsn)
		if err != nil || u.Scheme != "postgresql" || u.Hostname() != "127.0.0.1" || u.Port() == "" ||
			(u.Path != "/pr19api" && u.Path != "/pr20api") || u.RawQuery != "sslmode=disable" || u.User.Username() == "" {
			t.Fatal("expected a local PostgreSQL URL for the disposable pr19api or pr20api database")
		}
		connect, stop := context.WithTimeout(ctx, 10*time.Second)
		db, err := store.New(connect, dsn, 2, 1, slog.Default())
		stop()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(db.Close)
		receipts = changes.NewService(store.NewChangeReceiptStore(db.Pool), nil)
		t.Log("tracking live writes with PostgreSQL receipts")
	}
	namespaces := admin.CoreV1().Namespaces()
	ns, err := namespaces.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "byoai19-"}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := namespaces.Delete(cleanup, ns.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &ns.UID}}); err != nil {
			t.Errorf("delete test namespace %s: %v", ns.Name, err)
		}
	})

	deployments := clients.typed.AppsV1().Deployments(ns.Name)
	services := clients.typed.CoreV1().Services(ns.Name)
	if _, err := deployments.Get(ctx, "web", metav1.GetOptions{}); !apierrors.IsForbidden(err) {
		t.Fatalf("expected forbidden impersonated read before role binding, got %v", err)
	}
	verbs := []string{"get", "create", "update"}
	role, err := admin.RbacV1().Roles(ns.Name).Create(ctx, &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{Name: "writer"},
		Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{"apps"}, Resources: []string{"deployments"}, Verbs: verbs},
			{APIGroups: []string{""}, Resources: []string{"services"}, Verbs: verbs},
		},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_, err = admin.RbacV1().RoleBindings(ns.Name).Create(ctx, &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "writer"},
		Subjects:   []rbacv1.Subject{{Kind: "User", APIGroup: rbacv1.GroupName, Name: user.KubernetesUsername}},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: role.Name},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	err = wait.PollUntilContextTimeout(ctx, 100*time.Millisecond, 5*time.Second, true, func(ctx context.Context) (bool, error) {
		_, err := deployments.Get(ctx, "web", metav1.GetOptions{})
		if apierrors.IsForbidden(err) {
			return false, nil
		}
		if apierrors.IsNotFound(err) {
			return true, nil
		}
		return false, err
	})
	if err != nil {
		t.Fatalf("waiting for impersonated access: %v", err)
	}

	c, dep, svc := constraintExample(t)
	mapper := meta.NewDefaultRESTMapper(nil)
	for _, obj := range []*unstructured.Unstructured{dep, svc} {
		obj.SetNamespace(ns.Name)
		mapper.Add(obj.GroupVersionKind(), meta.RESTScopeNamespace)
	}
	clients.target = &k8s.TargetSchema{ClusterID: "staging", Generation: "gen", Mapper: mapper}
	planner := Planner{Clients: clients}
	c.Namespace = ns.Name
	// The validator requires positive replicas. Leave the runner ServiceAccount
	// absent so the Deployment cannot start Pods in the disposable namespace.
	c.Images = []string{"registry.k8s.io/pause:3.10"}
	spec := dep.Object["spec"].(map[string]any)
	pod := spec["template"].(map[string]any)["spec"].(map[string]any)
	pod["containers"].([]any)[0].(map[string]any)["image"] = c.Images[0]
	preview := func(verb, depPin, svcPin string) *approvalFixture {
		t.Helper()
		q := contract.Scope{
			ActorID: user.ID, SessionID: user.SessionID, Groups: user.KubernetesGroups,
			ClusterID: "staging", Generation: "gen", BindingID: uuid.NewString(), PolicyRev: 3,
			AgentID: "deployment", AgentRev: 1, Namespaces: []string{ns.Name}, ExpiresAt: time.Now().UTC().Add(time.Hour),
			Fields:  []string{"status"},
			Targets: []string{"apps/v1/deployments/" + ns.Name + "/web/" + depPin, "core/v1/services/" + ns.Name + "/entry/" + svcPin},
		}
		scope := Scope{Decision: contract.Decision{Allowed: true, Level: 3, Scope: q}, Constraints: c, GrantID: uuid.NewString(), OperationID: uuid.NewString()}
		d, err := json.Marshal(dep)
		if err != nil {
			t.Fatal(err)
		}
		s, err := json.Marshal(svc)
		if err != nil {
			t.Fatal(err)
		}
		plan, err := planner.Preview(ctx, scope, []byte(fmt.Sprintf("%s\n---\n%s", d, s)))
		if err != nil || !plan.ApprovalEligible || len(plan.Items) != 2 {
			t.Fatalf("%s preview: eligible=%v items=%d err=%v", verb, plan.ApprovalEligible, len(plan.Items), err)
		}
		for _, item := range plan.Items {
			if item.Verb != verb || len(item.DryRun) == 0 {
				t.Fatalf("%s preview for %s missing dry run or wrong verb %q", verb, item.Target, item.Verb)
			}
		}
		var admitted appsv1.Deployment
		if err := json.Unmarshal(plan.Items[0].DryRun, &admitted); err != nil || admitted.Spec.Strategy.Type != appsv1.RollingUpdateDeploymentStrategyType {
			t.Fatalf("missing server-defaulted Deployment strategy: %v", err)
		}
		var service corev1.Service
		if err := json.Unmarshal(plan.Items[1].DryRun, &service); err != nil || service.Spec.SessionAffinity != corev1.ServiceAffinityNone {
			t.Fatalf("missing server-defaulted Service session affinity: %v", err)
		}
		return &approvalFixture{scope: scope, plan: plan, receipts: make(map[uuid.UUID]*store.ChangeReceipt)}
	}
	approve := func(f *approvalFixture) *Executor {
		t.Helper()
		e := &Executor{Clients: k8s.SingleWriteClients{ClusterClients: clients}, Policy: f, Store: f, Changes: f, OperationID: uuid.New(), ClusterID: "staging",
			Audit: func(_ context.Context, _ *auth.User, _ Plan, _ *contract.OperationItem, run func() error) error {
				return run()
			}}
		if receipts != nil {
			e.Changes = receipts
		}
		if id, err := e.Approve(ctx, user, f.plan.ID, f.plan.Digest); err != nil || id == uuid.Nil {
			t.Fatalf("%s approval: %v items=%+v", f.plan.Items[0].Verb, err, f.op.Items)
		}
		return e
	}
	create := preview("create", "absent", "absent")
	if _, err := deployments.Get(ctx, "web", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("expected absent Deployment after preview, got %v", err)
	}
	if _, err := services.Get(ctx, "entry", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("expected absent Service after preview, got %v", err)
	}
	executor := approve(create)
	// Let the controllers finish the initial status writes before pinning
	// resourceVersions. A changed version correctly invalidates an approval.
	var original *appsv1.Deployment
	err = wait.PollUntilContextTimeout(ctx, 100*time.Millisecond, 20*time.Second, true, func(ctx context.Context) (bool, error) {
		d, err := deployments.Get(ctx, "web", metav1.GetOptions{})
		if err != nil {
			return false, err
		}
		original = d
		for _, cond := range d.Status.Conditions {
			if cond.Type == appsv1.DeploymentReplicaFailure && cond.Status == corev1.ConditionTrue {
				return d.Status.ObservedGeneration == d.Generation, nil
			}
		}
		return false, nil
	})
	if err != nil {
		t.Fatalf("waiting for Deployment status: %v", err)
	}
	entry, err := services.Get(ctx, "entry", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if original.UID == "" || *original.Spec.Replicas != 2 || entry.UID == "" || entry.Spec.ClusterIP == "" || entry.Spec.Ports[0].Port != 80 {
		t.Fatal("missing approved replicas, Service port or allocated identity")
	}
	// The writes succeeded, but the missing ServiceAccount blocks the rollout.
	// A matching Service configuration says nothing about endpoint readiness.
	verification, err := executor.VerifyRollout(ctx, user, create.op.ID)
	if err != nil || verification.OperationID != create.op.ID || len(verification.Items) != 2 {
		t.Fatalf("verify create: %v items=%+v", err, verification.Items)
	}
	deployment, service := verification.Items[0], verification.Items[1]
	if deployment.Status != "failed" || deployment.Generation == nil || *deployment.Generation != original.Generation ||
		deployment.ObservedGeneration == nil || *deployment.ObservedGeneration != original.Generation ||
		deployment.DesiredReplicas == nil || *deployment.DesiredReplicas != 2 ||
		deployment.AvailableReplicas == nil || *deployment.AvailableReplicas != 0 || service.Status != "healthy" {
		t.Fatalf("expected failed Deployment and matching Service, got %+v", verification.Items)
	}

	spec["replicas"] = int64(1)
	svc.Object["spec"].(map[string]any)["ports"].([]any)[0].(map[string]any)["port"] = int64(8080)
	update := preview("update", string(original.UID), string(entry.UID))
	for i, obj := range []metav1.Object{original, entry} {
		item := update.plan.Items[i]
		if item.UID != string(obj.GetUID()) || item.ResourceVersion != obj.GetResourceVersion() {
			t.Fatalf("update preview omitted or changed %s preconditions", item.Target)
		}
	}
	approve(update)
	updated, err := deployments.Get(ctx, "web", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	changed, err := services.Get(ctx, "entry", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if updated.UID != original.UID || *updated.Spec.Replicas != 1 ||
		changed.UID != entry.UID || changed.Spec.ClusterIP != entry.Spec.ClusterIP || changed.Spec.Ports[0].Port != 8080 {
		t.Fatal("update lost an approved change, replaced an object or changed the allocated Service IP")
	}
	if receipts != nil {
		for _, f := range []*approvalFixture{create, update} {
			for i, obj := range []metav1.Object{updated, changed} {
				item := f.plan.Items[i]
				r, err := receipts.Get(ctx, uuid.MustParse(item.OperationID))
				if err != nil || r == nil || r.State != store.ReceiptApplied || r.OwnerID != user.ID ||
					r.ClusterID != "staging" || r.ClusterGeneration != "gen" || len(r.Objects) != 1 ||
					r.Objects[0].UID != string(obj.GetUID()) || r.Objects[0].Namespace != ns.Name || r.Objects[0].Name != obj.GetName() {
					t.Fatalf("missing or incorrect %s receipt for %s: %v", item.Verb, item.Target, err)
				}
			}
		}
	}
}
