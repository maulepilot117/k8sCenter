package change

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/ai/native"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/k8s"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/rest"
)

// Check both contexts and the receipt database before either cluster is mutated.
func launchContextPair(t *testing.T, primary string, first *rest.Config) (string, *rest.Config) {
	t.Helper()
	second, peer := admissionConfig(t, os.Getenv("KUBECENTER_AI_TEST_SECOND_KUBECONFIG"))
	allowed := strings.Split(os.Getenv("AI_TEST_CONTEXT_ALLOWLIST"), ",")
	for _, name := range []string{primary, second} {
		if !strings.HasPrefix(name, "kind-byoai21-") || name == "kind-byoai21-" || len(allowed) != 2 || !slices.Contains(allowed, name) {
			t.Fatal("AI_TEST_CONTEXT_ALLOWLIST must contain exactly the two kind-byoai21-* context names")
		}
	}
	if primary == second || first.Host == peer.Host || bytes.Equal(first.CAData, peer.CAData) {
		t.Fatal("launch requires two distinct disposable kind clusters")
	}
	u, err := url.Parse(os.Getenv("KUBECENTER_TEST_DATABASE_URL"))
	if err != nil || u.Scheme != "postgresql" || u.Hostname() != "127.0.0.1" || u.Port() == "" ||
		u.Path != "/pr20api" || u.RawQuery != "sslmode=disable" || u.User.Username() == "" || u.Fragment != "" {
		t.Fatal("launch requires the disposable local PostgreSQL pr20api database")
	}
	return second, peer
}

// Route the production evidence collector to the two explicit API endpoints.
type launchTarget map[string]*rest.Config

func (r launchTarget) RESTConfigForCluster(_ context.Context, id, username string, groups []string) (*rest.Config, error) {
	if r[id] == nil || username == "" {
		return nil, contract.ErrDispatchDenied
	}
	cfg := rest.CopyConfig(r[id])
	cfg.Impersonate = rest.ImpersonationConfig{UserName: username, Groups: groups}
	return cfg, nil
}

func (r launchTarget) TargetSchemaFor(_ context.Context, id, _ string, _ []string) (*k8s.TargetSchema, error) {
	if r[id] == nil {
		return nil, contract.ErrDispatchDenied
	}
	return &k8s.TargetSchema{ClusterID: id, Generation: "gen"}, nil
}

func TestAILaunchClusters(t *testing.T) {
	path, primarySet := os.LookupEnv("KUBECENTER_AI_TEST_KUBECONFIG")
	_, secondSet := os.LookupEnv("KUBECENTER_AI_TEST_SECOND_KUBECONFIG")
	_, allowSet := os.LookupEnv("AI_TEST_CONTEXT_ALLOWLIST")
	if !primarySet && !secondSet && !allowSet {
		t.Skip("requires two disposable BYOAI launch clusters")
	}
	primary, first := admissionConfig(t, path)
	second, peer := launchContextPair(t, primary, first)
	targets := launchTarget{primary: first, second: peer}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	namespace := "byoai21-" + uuid.NewString()[:8]
	owners := map[string]string{primary: "alice", second: "bob"}
	pins := make(map[string]string)
	for id, owner := range owners {
		admin, _ := admissionClient(t, targets[id], &auth.User{KubernetesUsername: owner})
		namespaces := admin.CoreV1().Namespaces()
		ns, err := namespaces.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}, metav1.CreateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			cleanup, stop := context.WithTimeout(context.Background(), 10*time.Second)
			defer stop()
			if err := namespaces.Delete(cleanup, namespace, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &ns.UID}}); err != nil {
				t.Errorf("delete test namespace on %s: %v", id, err)
			}
		})
		cm, err := admin.CoreV1().ConfigMaps(namespace).Create(ctx, &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: "shared"}, Data: map[string]string{"private": "canary-" + id},
		}, metav1.CreateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		pins[id] = "core/v1/configmaps/" + namespace + "/shared/" + string(cm.UID)
		role, err := admin.RbacV1().Roles(namespace).Create(ctx, &rbacv1.Role{
			ObjectMeta: metav1.ObjectMeta{Name: "reader"},
			Rules:      []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"configmaps"}, ResourceNames: []string{"shared"}, Verbs: []string{"get"}}},
		}, metav1.CreateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		_, err = admin.RbacV1().RoleBindings(namespace).Create(ctx, &rbacv1.RoleBinding{
			ObjectMeta: metav1.ObjectMeta{Name: "reader"},
			Subjects:   []rbacv1.Subject{{Kind: "User", APIGroup: rbacv1.GroupName, Name: owner}},
			RoleRef:    rbacv1.RoleRef{Kind: "Role", APIGroup: rbacv1.GroupName, Name: role.Name},
		}, metav1.CreateOptions{})
		if err != nil {
			t.Fatal(err)
		}
	}
	if pins[primary] == pins[second] {
		t.Fatal("overlapping objects must have distinct identities")
	}
	for id, owner := range owners {
		for _, name := range []string{"alice", "bob"} {
			launchIsolation(t, ctx, targets, id, namespace, pins[id], name, owner == name)
		}
	}
	// Keep admission on the validated endpoint even if a kubeconfig changes.
	t.Run("TestAIRealAdmission", func(t *testing.T) { runRealAdmission(t, first) })
	t.Run("TestAICanaryScale", func(t *testing.T) { runScaleCanary(t, first, namespace) })
}

func launchIsolation(t *testing.T, ctx context.Context, targets launchTarget, id, namespace, pin, name string, allowed bool) {
	t.Helper()
	u := &auth.User{ID: name, SessionID: "session-" + name, KubernetesUsername: name}
	_, clients := admissionClient(t, targets[id], u)
	err := wait.PollUntilContextTimeout(ctx, 100*time.Millisecond, 5*time.Second, true, func(ctx context.Context) (bool, error) {
		cm, err := clients.typed.CoreV1().ConfigMaps(namespace).Get(ctx, "shared", metav1.GetOptions{})
		if apierrors.IsForbidden(err) {
			return !allowed, nil
		}
		if err != nil {
			return false, err
		}
		if !allowed || cm.Data["private"] != "canary-"+id {
			return false, errors.New("unexpected ConfigMap access or cluster")
		}
		return true, nil
	})
	if err != nil {
		t.Fatalf("%s on %s: %v", name, id, err)
	}
	scope := contract.Scope{
		ActorID: name, SessionID: u.SessionID, ClusterID: id, Generation: "gen", BindingID: id, PolicyRev: 1,
		RouteID: "synthetic", RouteRev: 1, AgentID: "review", AgentRev: 1, Model: "fixture", Profile: "balanced",
		Namespaces: []string{namespace}, Targets: []string{pin}, Tools: []string{"metadata"}, Fields: []string{"metadata"},
		ExpiresAt: time.Now().Add(time.Minute),
	}
	collector := native.Collector{Clients: targets, Authorize: func(context.Context, contract.Scope, contract.ToolRef) (*auth.User, contract.Decision, error) {
		return u, contract.Decision{Allowed: true, Scope: scope, Level: 1}, nil
	}}
	evidence, err := collector.Collect(ctx, scope, "metadata", []byte(fmt.Sprintf(`{"target":%q}`, pin)))
	if !allowed {
		if !errors.Is(err, contract.ErrDispatchDenied) || len(evidence) != 0 {
			t.Fatalf("%s on %s: expected forbidden read with zero evidence, got %d records, %v", name, id, len(evidence), err)
		}
	} else if err != nil || len(evidence) != 1 || !evidence[0].Available || evidence[0].Scope.ClusterID != id ||
		evidence[0].Target != pin || bytes.Contains(evidence[0].Sanitized, []byte("canary-")) {
		t.Fatalf("%s on %s: expected pinned metadata only, got %d records, %v", name, id, len(evidence), err)
	}
	t.Logf("%s on %s: allowed=%t evidence=%d", name, id, allowed, len(evidence))
}
