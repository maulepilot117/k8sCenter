package ai_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/ai/knowledge"
	"github.com/kubecenter/kubecenter/internal/ai/provider"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/store"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic/fake"
)

func TestAIKnowledgeInvestigation(t *testing.T) {
	ctx := t.Context()
	db := transferDatabase(t)
	s := store.NewAIStore(db, "local", strings.Repeat("k", 32))
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	owner := &auth.User{ID: uuid.NewString(), SessionID: uuid.NewString(), KubernetesUsername: "owner"}
	viewer := &auth.User{ID: uuid.NewString(), SessionID: uuid.NewString(), KubernetesUsername: "viewer", KubernetesGroups: []string{"oncall"}}
	must(store.NewClusterStore(db.Pool, "").EnsureLocal(ctx, "local", "in-cluster"))
	c, err := s.SaveConnection(ctx, "admin", contract.Connection{Shared: true, Kind: "litellm", Endpoint: "https://gateway.example"}, []byte("fixture"))
	must(err)
	p, err := s.Policies(ctx, "local")
	must(err)
	now := time.Now().UTC().Truncate(time.Microsecond)
	dyn := fake.NewSimpleDynamicClient(runtime.NewScheme())
	deployments := dyn.Resource(schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}).Namespace("dev")
	for _, name := range []string{"first", "second"} {
		obj := &unstructured.Unstructured{}
		obj.SetAPIVersion("apps/v1")
		obj.SetKind("Deployment")
		obj.SetName(name)
		obj.SetUID("uid")
		obj.SetNamespace("dev")
		_, err = deployments.Create(ctx, obj, metav1.CreateOptions{})
		must(err)
		rule := contract.Policy{Effect: "allow", ActorIDs: []string{owner.ID, viewer.ID}, Profile: "balanced", Namespaces: []string{"dev"}, Targets: []string{"apps/v1/deployments/dev/" + name + "/uid"}, Fields: []string{"prompt", "instructions", "output", "memory", "status"}, Tools: []string{"deployment-status"}, ExpiresAt: now.Add(time.Hour)}
		route := c
		if name == "second" {
			route, err = s.SaveConnection(ctx, "admin", contract.Connection{Shared: true, Kind: "litellm", Endpoint: "https://secondary.example"}, []byte("fixture"))
			must(err)
		}
		p.Grants = append(p.Grants, contract.ExportGrant{ID: uuid.NewString(), RouteID: route.ID, RouteRev: route.Revision, AgentID: "sre", AgentRev: 1, Model: "review", Rules: []contract.Policy{rule}})
	}
	must(s.PutPolicies(ctx, "admin", p))
	must(s.CreateBudget(ctx, contract.Budget{ID: uuid.NewString(), ActorID: owner.ID, StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour), Calls: 10, Bytes: 8 << 20, Tokens: 100000}))
	svc := &ai.Service{Store: s, Agents: &ai.Registry{Store: s, Tools: ai.NativeTools()}, Clients: transferCluster{dyn: dyn}, Router: &ai.Router{Store: s, Policies: s, Destinations: &ai.DestinationPolicy{}}}
	i := ai.NewInvestigations(svc, s)
	i.Session = func(_ context.Context, id, sid string) (*auth.User, time.Time, error) {
		for _, u := range []*auth.User{owner, viewer} {
			if u.ID == id && u.SessionID == sid {
				return u, now.Add(time.Hour), nil
			}
		}
		return nil, time.Time{}, contract.ErrDispatchDenied
	}
	rec := &transferRecorder{}
	i.Prepare = func(route ai.Route, d contract.Decision, q contract.Request, max contract.Usage, m ai.Model) (ai.PreparedTransfer, error) {
		return provider.PrepareTransfer(provider.Dependencies{GatewayBinder: rec, Gateway: ai.GatewayPolicy{Kind: c.Kind, RouteID: c.ID, Revision: c.Revision, Endpoint: c.Endpoint, Model: m.ID, Tenant: "ops", Auth: "virtual", CredentialSHA256: sha256.Sum256([]byte("synthetic"))}, Model: m, Maximum: max, Timeout: 5 * time.Second, Route: route, Decision: d}, q, "investigation")
	}
	i.Model = func(context.Context, string, int64, string) (contract.ModelSnapshot, error) {
		return contract.ModelSnapshot{RouteID: c.ID, RouteRev: c.Revision, Model: "review", ContextLimit: new(int64(4096)), Streaming: new(true)}, nil
	}
	k := i.Knowledge("local")
	pref, err := k.Save(ctx, owner, "", knowledge.Input{Kind: "preference", Content: "Use compact tables"})
	must(err)
	in := ai.InvestigationInput{GrantID: p.Grants[0].ID, MemoryID: pref.ID, Message: "Check deployment health"}
	if _, err = i.Start(ctx, owner, "local", in); !errors.Is(err, contract.ErrInvalidJob) {
		t.Fatal("persisted private preference", err)
	}
	in.Temporary = true
	id, err := i.Start(ctx, owner, "local", in)
	must(err)
	l, err := s.Claim(ctx, uuid.NewString(), "shared")
	must(err)
	must(i.Advance(ctx, l, contract.Event{JobID: l.JobID, Kind: "collect", Sequence: 1}))
	action, err := i.Next(ctx, l)
	must(err)
	if action != "parked" {
		t.Fatal(action)
	}
	preview, err := i.Preview(ctx, owner, "local", l.JobID)
	must(err)
	if !slices.ContainsFunc(preview.Request.Messages, func(m contract.Message) bool { return m.Role == "user" && strings.Contains(m.Content, pref.Content) }) {
		t.Fatal("missing consent preview")
	}
	if _, err = k.Save(ctx, owner, "", knowledge.Input{Kind: "fact", SourceIDs: []string{id}, Content: "must not persist"}); err == nil {
		t.Fatal("temporary provenance accepted")
	}
	frame, _, err := i.NextEvent(ctx, owner, "local", id, 0, "")
	must(err)
	must(k.Forget(ctx, owner, pref.ID, pref.Revision))
	if _, err = i.Preview(ctx, owner, "local", l.JobID); err == nil {
		t.Fatal("revoked preview")
	}
	if _, _, err = i.NextEvent(ctx, owner, "local", id, frame.Sequence, frame.Cursor); err == nil {
		t.Fatal("revoked stream resumed")
	}
	i.Sweep(ctx, time.Now())
	if i.TemporaryBytes() != 0 || rec.calls != 0 {
		t.Fatal("temporary content retained or sent")
	}
	// The worker has already marked the job failed when a slow client
	// finishes reading the stream and requests the terminal detail.
	for _, cleanup := range []string{"stop", "idle", "forget"} {
		if cleanup == "forget" {
			pref, err = k.Save(ctx, owner, "", knowledge.Input{Kind: "preference", Content: "Use compact tables"})
			must(err)
			in.MemoryID = pref.ID
		} else {
			in.MemoryID = ""
		}
		id, err := i.Start(ctx, owner, "local", in)
		must(err)
		l, err := s.Claim(ctx, uuid.NewString(), "shared")
		must(err)
		if action, err := i.Next(ctx, l); err != nil || action != "parked" {
			t.Fatal(action, err)
		}
		v, err := i.Detail(ctx, owner, "local", id)
		must(err)
		digest, err := hex.DecodeString(v.Digest)
		must(err)
		preview, err := i.Preview(ctx, owner, "local", l.JobID)
		must(err)
		_, err = i.Approve(ctx, owner, preview, uuid.NewString(), [32]byte(digest))
		must(err)
		l, err = s.Claim(ctx, uuid.NewString(), "shared")
		must(err)
		rec.truncated = true
		must(i.Dispatch(ctx, l))
		rec.truncated = false
		if action, err := i.Next(ctx, l); err != nil || action != "parked" {
			t.Fatal(action, err)
		}
		var state string
		must(db.Pool.QueryRow(ctx, "SELECT status FROM ai_jobs WHERE id=$1", l.JobID).Scan(&state))
		if state != "failed" {
			t.Fatal("truncated job remained live", state)
		}
		var last contract.AnswerEvent
		done := false
		for range 20 {
			e, end, err := i.NextEvent(ctx, owner, "local", id, last.Sequence, last.Cursor)
			must(err)
			if end {
				done = true
				break
			}
			if e.Sequence != last.Sequence+1 || e.Kind == "delta" {
				t.Fatal("stalled stream or released truncated answer", e)
			}
			last = e
		}
		if !done || last.Kind != "terminal" || last.Payload.State != "denied" {
			t.Fatal("missing terminal event", last)
		}
		v, err = i.Detail(ctx, owner, "local", id)
		must(err)
		if !v.Temporary || v.State != "denied" || v.Reason != "output_limit" || v.OutputTokenLimit != 1024 || len(v.Messages) != 1 || v.CanFollowUp == nil || *v.CanFollowUp {
			t.Fatal("incorrect temporary truncation detail")
		}
		if err := i.Change(ctx, owner, "local", id, ai.InvestigationInput{JobID: l.JobID, Message: "More"}, false); !errors.Is(err, contract.ErrConflict) {
			t.Fatal("accepted follow-up", err)
		}
		other := *owner
		other.SessionID = uuid.NewString()
		if _, err := i.Detail(ctx, &other, "local", id); !errors.Is(err, contract.ErrNoJob) {
			t.Fatal("another session read temporary detail", err)
		}
		if err := i.Stop(ctx, &other, "local", id, uuid.NewString()); !errors.Is(err, contract.ErrDispatchDenied) {
			t.Fatal("another session stopped temporary result", err)
		}
		switch cleanup {
		case "stop":
			must(i.Stop(ctx, owner, "local", id, uuid.NewString()))
		case "idle":
			i.Sweep(ctx, time.Now().Add(contract.ConsentLifetime))
		case "forget":
			must(k.Forget(ctx, owner, pref.ID, pref.Revision))
			if _, err := i.Detail(ctx, owner, "local", id); !errors.Is(err, contract.ErrNoJob) {
				t.Fatal("forgotten preference remained readable", err)
			}
			i.Sweep(ctx, time.Now())
		}
		if _, err := i.Detail(ctx, owner, "local", id); !errors.Is(err, contract.ErrNoJob) || i.TemporaryBytes() != 0 {
			t.Fatal("temporary result survived", cleanup, err)
		}
	}
	ids, err := s.ListThreadIDs(ctx, owner.ID, "local")
	must(err)
	if len(ids) != 0 {
		t.Fatal("memory leaked into history")
	}

	var roots []string
	for _, grant := range p.Grants {
		root, err := i.Start(ctx, owner, "local", ai.InvestigationInput{GrantID: grant.ID, Message: "private discussion"})
		must(err)
		roots = append(roots, root)
	}
	m, err := k.Save(ctx, owner, "", knowledge.Input{Kind: "fact", SourceIDs: roots, Content: "both deployments observed", Audience: knowledge.Audience{Groups: []string{"oncall"}}})
	must(err)
	got, err := k.Read(ctx, viewer, m.ID)
	must(err)
	if got.Content != m.Content || len(got.Sources) != 2 || got.Sources[0].Scope.AgentPin != "" || got.Sources[0].Scope.SessionID != "" {
		t.Fatal("invalid shared source closure")
	}
	if _, err = i.Detail(ctx, viewer, "local", roots[0]); err == nil {
		t.Fatal("shared private history")
	}
	share, err := k.Save(ctx, owner, "", knowledge.Input{Kind: "share", SourceIDs: roots[1:], Content: "Reviewed deployment", Audience: knowledge.Audience{Groups: []string{"oncall"}}})
	must(err)
	timeline, err := k.Team(ctx, viewer, roots[1], share.ID, share.Revision)
	must(err)
	if report := timeline.ReviewedReport(); !strings.Contains(report, share.Content) || strings.Contains(report, "private discussion") || strings.Contains(report, pref.Content) {
		t.Fatal("report must include only reviewed material")
	}
	viewer.KubernetesGroups = nil
	if _, err = k.Read(ctx, viewer, m.ID); err == nil {
		t.Fatal("group revocation bypass")
	}
	if _, err = k.Team(ctx, viewer, roots[1], share.ID, share.Revision); err == nil {
		t.Fatal("revoked viewer retained timeline")
	}
	viewer.KubernetesGroups = []string{"oncall"}
	must(deployments.Delete(ctx, "second", metav1.DeleteOptions{}))
	if hits, err := k.Search(ctx, viewer, "both"); err != nil || len(hits) > 0 {
		t.Fatal("unreadable source survived in search", err)
	}
	if _, err = k.Export(ctx, viewer, m.ID); err == nil {
		t.Fatal("exported revoked content")
	}
	if _, err = k.Team(ctx, viewer, roots[1], share.ID, share.Revision); err == nil {
		t.Fatal("report remained visible after source deletion")
	}
	must(k.ForgetBound(ctx, owner, share.ID, share.Revision, roots[1]))
	must(k.Forget(ctx, owner, m.ID, m.Revision))
}
