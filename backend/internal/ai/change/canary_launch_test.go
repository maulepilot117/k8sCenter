package change

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/ai/monitor"
	"github.com/kubecenter/kubecenter/internal/ai/remediation"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/changes"
	"github.com/kubecenter/kubecenter/internal/config"
	"github.com/kubecenter/kubecenter/internal/store"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	ktest "k8s.io/client-go/testing"
)

// These synthetic authorities are restricted to the test binary. In
// particular they never read permits or observations from an HTTP caller.
type canarySource struct {
	monitor.Repository
	m               contract.Monitor
	event           monitor.Trigger
	enabled         bool
	level           int
	records, alerts []remediation.Status
}

func (f *canarySource) Monitor(_ context.Context, id string) (contract.Monitor, error) {
	if id != f.m.ID {
		return contract.Monitor{}, contract.ErrNoJob
	}
	return f.m, nil
}
func (f *canarySource) PutMonitor(_ context.Context, m contract.Monitor) error         { f.m = m; return nil }
func (f *canarySource) AIPaused(context.Context) (bool, error)                         { return false, nil }
func (f *canarySource) SetAIPaused(context.Context, string, string, bool) (int, error) { return 0, nil }
func (f *canarySource) lookup(_ context.Context, id string) (monitor.Trigger, error) {
	if id != f.event.EventID {
		return monitor.Trigger{}, contract.ErrNoJob
	}
	return f.event, nil
}

func canarySetup(t *testing.T, p remediation.Permit, target canaryTarget) (*monitor.MonitorService, *canarySource, remediation.Config) {
	t.Helper()
	r := p.Rule
	targetID := "apps/v1/deployments/" + r.Namespace + "/" + r.Name + "/" + r.UID
	cfg := contract.MonitorConfig{GrantID: uuid.NewString(), IdentityID: r.IdentityID, Target: targetID, Source: "alert", Severity: "critical",
		Unattended: true, Fields: []string{"metadata", "output"}, Budget: contract.Usage{Bytes: 8192, BytesKnown: true, InputTokens: 1024, InputKnown: true, OutputTokens: 128, OutputKnown: true, CostKnown: true, CostMicros: 50, Currency: "USD"},
		CooldownSeconds: 60, QueueSeconds: 300, Maintenance: []contract.MaintenanceWindow{}, Audience: "owner", Destinations: []string{"inbox"}}
	pin := contract.Scope{ActorID: p.OwnerID, SessionID: "monitor:fixture", ClusterID: p.ClusterID, Generation: p.Generation, BindingID: p.BindingID,
		PolicyRev: 1, AgentID: "fixture", AgentRev: 1, RouteID: "fixture", RouteRev: 1, Model: "fixture", Fields: cfg.Fields, Targets: []string{targetID}, MaxBytes: cfg.Budget.Bytes, ExpiresAt: r.ExpiresAt}
	f := &canarySource{enabled: true, level: 4, m: contract.Monitor{ID: p.MonitorID, OwnerID: p.OwnerID, ClusterID: p.ClusterID, State: "active", Revision: p.MonitorRevision, Config: cfg, Pin: pin},
		event: monitor.Trigger{EventID: "trigger", Source: "alert", Origin: "alertmanager", Transition: "firing", TargetUID: r.UID, RuleRevision: p.MonitorRevision, ObservedAt: time.Now()}}
	svc := &monitor.MonitorService{Store: f, Pause: ai.NewPauseController(t.Context(), f, nil), Paused: func() bool { return false },
		Authority: func(context.Context, contract.Monitor) (*auth.User, contract.Decision, error) {
			return &auth.User{ID: p.OwnerID, SessionID: pin.SessionID}, contract.Decision{Allowed: f.enabled, Level: f.level, Scope: pin}, nil
		}}
	c := remediation.Config{Enabled: true, Permit: p, Target: target, Authorize: func(context.Context, string, string) (remediation.Permit, error) { return p, nil },
		Record: func(ctx context.Context, s remediation.Status) error {
			f.records = append(f.records, s)
			return ctx.Err()
		},
		Notify: func(ctx context.Context, s remediation.Status) error {
			f.alerts = append(f.alerts, s)
			return ctx.Err()
		}}
	return svc, f, c
}

func TestAICanaryMonitor(t *testing.T) {
	for _, name := range []string{"off", "stale event", "monitor replaced", "monitor revoked", "downgraded", "review revoked during fence",
		"review revoked during final HPA list", "strict consent", "quiet hours", "paused", "lost response"} {
		t.Run(name, func(t *testing.T) {
			target, p, _, writes := canaryFixture(t, "lost response")
			svc, f, c := canarySetup(t, p, target)
			livePermit := p
			if name == "review revoked during final HPA list" {
				c.Authorize = func(context.Context, string, string) (remediation.Permit, error) { return livePermit, nil }
				lists := 0
				typed := target.Clients.(*canaryRouter).typed.(*fake.Clientset)
				typed.PrependReactor("list", "horizontalpodautoscalers", func(ktest.Action) (bool, runtime.Object, error) {
					lists++
					// Initial observation, receipt observation, then the final ownership read.
					if lists == 3 {
						livePermit.Approved = false
					}
					return false, nil, nil
				})
			}
			if name == "review revoked during fence" {
				checks := 0
				authority := svc.Authority
				svc.Authority = func(ctx context.Context, m contract.Monitor) (*auth.User, contract.Decision, error) {
					checks++
					return authority(ctx, m)
				}
				c.Authorize = func(context.Context, string, string) (remediation.Permit, error) {
					live := p
					live.Approved = checks < 2
					return live, nil
				}
			}
			install := config.AIConfig{Enabled: true, RemediationCanary: name != "off"}
			err := svc.BindCanary(install, c, f.lookup)
			if name == "off" {
				if err == nil || svc.CanaryStatus().State != "locked" {
					t.Fatal("disabled binding")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			switch name {
			case "stale event":
				f.event.ObservedAt = time.Now().Add(-2 * time.Minute)
			case "monitor replaced":
				f.m.Revision++
			case "monitor revoked":
				f.enabled = false
			case "downgraded":
				f.level = 1
			case "strict consent":
				f.m.Strict = true
			case "quiet hours":
				f.m.Config.Maintenance = []contract.MaintenanceWindow{{Start: 0, End: 1440}}
			case "paused":
				if _, err := svc.Pause.Set(t.Context(), p.OwnerID, p.ClusterID, true); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := svc.TriggerCanary(t.Context(), p.MonitorID, "trigger"); err == nil {
				t.Fatal("unsafe success")
			}
			want := int32(0)
			if name == "lost response" {
				want = 1
			}
			if writes.Load() != want || svc.CanaryStatus().State != "stopped" || len(f.alerts) != 1 || f.alerts[0] != svc.CanaryStatus() {
				t.Fatalf("writes=%d status=%+v", writes.Load(), svc.CanaryStatus())
			}
			if name == "review revoked during final HPA list" && (livePermit.Approved || svc.CanaryStatus().Reason != "access_changed") {
				t.Fatalf("missed final revocation: approved=%t status=%+v", livePermit.Approved, svc.CanaryStatus())
			}
		})
	}
}

// Called only after launchContextPair has validated two distinct disposable
// kind clusters and the isolated pr20api database. Reuse its private namespace
// and UID-pinned cleanup. No pods pull images or mount service account tokens.
func runScaleCanary(t *testing.T, cfg *rest.Config, ns string) {
	ctx, cancel := context.WithTimeout(t.Context(), 120*time.Second)
	defer cancel()
	const delegate = "kubecenter-monitor:pilot"
	admin, clients := admissionClient(t, cfg, &auth.User{KubernetesUsername: delegate})
	nodes, err := admin.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil || len(nodes.Items) != 1 {
		t.Fatal("expected one disposable kind node", err)
	}
	var image string
	for _, img := range nodes.Items[0].Status.Images {
		for _, name := range img.Names {
			if strings.HasPrefix(name, "registry.k8s.io/pause:") {
				image = name
			}
		}
	}
	if image == "" {
		t.Fatal("no local pause image")
	}
	labels := map[string]string{"app": "scale-canary"}
	api := admin.AppsV1().Deployments(ns)
	d, err := api.Create(ctx, &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "canary"},
		Spec: appsv1.DeploymentSpec{Replicas: new(int32(1)), Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: corev1.PodSpec{
				AutomountServiceAccountToken: new(false), Containers: []corev1.Container{{Name: "pause", Image: image, ImagePullPolicy: corev1.PullNever}},
			}}}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// Only fixture setup has administrative privileges. Execution uses the
	// named delegate and cannot write the parent Deployment or another scale.
	role, err := admin.RbacV1().Roles(ns).Create(ctx, &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: "canary"}, Rules: []rbacv1.PolicyRule{
		{APIGroups: []string{"apps"}, Resources: []string{"deployments"}, ResourceNames: []string{d.Name}, Verbs: []string{"get"}},
		{APIGroups: []string{"apps"}, Resources: []string{"deployments/scale"}, ResourceNames: []string{d.Name}, Verbs: []string{"patch"}},
		{APIGroups: []string{"autoscaling"}, Resources: []string{"horizontalpodautoscalers"}, Verbs: []string{"list"}},
	}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_, err = admin.RbacV1().RoleBindings(ns).Create(ctx, &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "canary"},
		Subjects: []rbacv1.Subject{{Kind: "User", APIGroup: rbacv1.GroupName, Name: delegate}},
		RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: role.Name}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.New(ctx, os.Getenv("KUBECENTER_TEST_DATABASE_URL"), 2, 1, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	receipts := changes.NewService(store.NewChangeReceiptStore(db.Pool), nil)
	audit := store.NewAIStore(db, "staging", "")
	var baseline *appsv1.Deployment
	err = wait.PollUntilContextTimeout(ctx, 500*time.Millisecond, 55*time.Second, true, func(ctx context.Context) (bool, error) {
		current, err := clients.typed.AppsV1().Deployments(ns).Get(ctx, d.Name, metav1.GetOptions{})
		if err != nil {
			return false, nil
		}
		if current.UID != d.UID {
			return false, errors.New("fixture replaced")
		}
		ok, err := canaryReady(current, 1)
		if !ok || err != nil {
			return false, nil
		}
		// A moving status revision would invalidate the conditional write.
		stable := baseline != nil && baseline.ResourceVersion == current.ResourceVersion
		baseline = current
		return stable, nil
	})
	if err != nil {
		t.Fatal("waiting for stable disposable deployment", err)
	}
	now := time.Now().UTC()
	p := remediation.Permit{MonitorID: uuid.NewString(), MonitorRevision: 1, OperationID: uuid.NewString(), ClusterID: "staging", Generation: "gen", BindingID: uuid.NewString(),
		OwnerID: "fixture", ReviewerID: "independent-fixture", ReviewID: "test-only", Level: 4, Approved: true, Disposable: true,
		Rule: remediation.Rule{Namespace: ns, Name: d.Name, UID: string(d.UID), IdentityID: "pilot", Limits: remediation.Limits{
			Effect: "scale-up", MinReplicas: 1, MaxReplicas: 2, Delta: 1, CPUThreshold: 80, MaxAttempts: 1, CooldownSeconds: 60, HealthDeadlineSeconds: 45,
			WindowStart: now.Add(-time.Minute), WindowEnd: now.Add(10 * time.Minute), ExpiresAt: now.Add(10 * time.Minute)}}}
	target := canaryTarget{Clients: &canaryRouter{typed: clients.typed, config: clients.config, generation: p.Generation}, Changes: receipts,
		Metrics: func(context.Context, remediation.Permit, *appsv1.Deployment, string) (remediation.Observation, error) {
			return remediation.Observation{UID: string(baseline.UID), ResourceVersion: baseline.ResourceVersion, Health: "degraded", CPUPercent: new(90), Attempts: new(0), ActiveOperations: new(0), ObservedAt: now}, nil
		}}
	svc, f, c := canarySetup(t, p, target)
	svc.Pause = ai.NewPauseController(ctx, audit, nil)
	attempt := uuid.NewString()
	c.Record = func(ctx context.Context, s remediation.Status) error {
		entry := contract.AuditEntry{ActorID: p.OwnerID, ApproverID: p.ReviewerID, OperationID: p.OperationID, AttemptID: attempt, Action: "plan.execute", Phase: "attempt", ClusterID: p.ClusterID, BindingID: p.BindingID, Tool: "remediation.canary", Target: p.MonitorID}
		if s.State == "stopped" {
			entry.Phase, entry.Outcome = "outcome", "failure"
			if s.Reason == "limit_reached" {
				entry.Outcome = "success"
			}
		}
		return audit.Record(ctx, entry)
	}
	if err := svc.BindCanary(config.AIConfig{Enabled: true, RemediationCanary: true}, c, f.lookup); err != nil {
		t.Fatal(err)
	}
	id, err := svc.TriggerCanary(ctx, p.MonitorID, "trigger")
	if err != nil || id != p.OperationID || len(f.alerts) != 1 || f.alerts[0].Reason != "limit_reached" {
		t.Fatalf("canary failed: %v %+v", err, svc.CanaryStatus())
	}
	if _, err = svc.TriggerCanary(ctx, p.MonitorID, "trigger"); err == nil {
		t.Fatal("rearmed without review")
	}
	receipt, err := receipts.Get(ctx, uuid.MustParse(id))
	if err != nil || receipt == nil || receipt.State != store.ReceiptApplied || len(receipt.Objects) != 1 || receipt.Objects[0].UID != string(d.UID) {
		t.Fatal("missing applied scale receipt", err)
	}
	live, err := api.Get(ctx, d.Name, metav1.GetOptions{})
	if err != nil || live.UID != d.UID || live.Generation != d.Generation+1 || *live.Spec.Replicas != 2 || live.Status.AvailableReplicas != 2 {
		t.Fatal("unexpected scale impact", err)
	}
}
