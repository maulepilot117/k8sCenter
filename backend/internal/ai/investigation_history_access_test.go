package ai

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/ai/knowledge"
	authorization "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
)

func TestHistoryRevocationMemorySelection(t *testing.T) {
	q := contract.Scope{Fields: []string{"memory"}, AccessID: "selection", AccessRev: 1}
	m := knowledge.Memory{Sources: []knowledge.Source{{Scope: q}}}
	q.AccessRev++
	if canUseMemory(m, q) {
		t.Fatal("reused saved evidence after model selection changed")
	}
	q.AccessID, q.AccessRev = "", 0
	if canUseMemory(m, q) {
		t.Fatal("reused selection evidence with legacy grant")
	}
}

type historyStore struct {
	ThreadStore
	knowledge.Store
	thread contract.Thread
	saved  knowledge.Memory
}

func (db *historyStore) LoadThread(context.Context, string, string, string) (contract.Thread, error) {
	return db.thread, nil
}
func (db *historyStore) ListThreadIDs(context.Context, string, string) ([]string, error) {
	return []string{db.thread.ID}, nil
}
func (db *historyStore) KnowledgeMeta(context.Context, string, string) (knowledge.Memory, error) {
	return db.saved, nil
}
func (db *historyStore) LoadKnowledge(context.Context, knowledge.Memory) (knowledge.Memory, error) {
	return db.saved, nil
}

type historyClients struct {
	readClients
	client kubernetes.Interface
}

func (c historyClients) ClientForCluster(_ context.Context, cluster, username string, groups []string) (kubernetes.Interface, error) {
	if cluster != "local" || username != "alice-k8s" || !slices.Equal(groups, []string{"ops"}) {
		return nil, contract.ErrDispatchDenied
	}
	return c.client, nil
}

func TestHistoryRevocation(t *testing.T) {
	ctx := t.Context()
	s, u, f, in := readFixture(t)
	in.Intent, in.Generation, in.Target = "investigate", "local", "core/v1/pods/dev/web/uid"
	d, err := s.ResolveRead(ctx, u, "local", in)
	if err != nil || !d.Allowed {
		t.Fatal(err)
	}
	q := d.Scope
	q.InvestigationID = uuid.NewString()
	q.ExpiresAt = time.Now().Add(-time.Minute)
	q.Until = q.ExpiresAt
	q.SessionID = "yesterday"
	client := fake.NewSimpleClientset()
	c := historyClients{readClients: s.Clients.(readClients), client: client}
	c.dyn = dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{{Version: "v1", Resource: "events"}: "EventList"})
	s.Clients = c
	allowed := true
	revokeDuringList := false
	client.PrependReactor("create", "selfsubjectaccessreviews", func(a ktesting.Action) (bool, runtime.Object, error) {
		r := a.(ktesting.CreateAction).GetObject().(*authorization.SelfSubjectAccessReview)
		want := authorization.ResourceAttributes{Namespace: "dev", Verb: "list", Version: "v1", Resource: "events"}
		if *r.Spec.ResourceAttributes != want {
			t.Fatalf("bad list authorization %+v", r.Spec.ResourceAttributes)
		}
		r.Status.Allowed = allowed
		if revokeDuringList {
			f.access.Revision++
		}
		return true, r, nil
	})
	add := func(group, kind, name, uid string) {
		t.Helper()
		gv, _ := schema.ParseGroupVersion(group)
		obj := &unstructured.Unstructured{Object: map[string]any{"apiVersion": group, "kind": kind, "metadata": map[string]any{"namespace": "dev", "name": name, "uid": uid}}}
		if _, err := c.dyn.Resource(gv.WithResource(strings.ToLower(kind)+"s")).Namespace("dev").Create(ctx, obj, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	add("v1", "Pod", "web", "uid")
	add("apps/v1", "ReplicaSet", "set", "r1")
	add("v1", "Event", "stamp", "e1")
	root := contract.ReadPin{Target: in.Target, Verb: "get"}
	child := contract.ReadPin{Target: "apps/v1/replicasets/dev/set/r1", Verb: "get"}
	event := contract.ReadPin{Target: "core/v1/events/dev/stamp/e1", Verb: "list"}
	h := history{ID: q.InvestigationID, JobID: uuid.NewString(), State: "complete", KubernetesUsername: u.KubernetesUsername, Sources: []sourceGrant{{Scope: q}},
		Messages: []contract.Message{{Role: "assistant", Content: "Private details"}},
		Evidence: []contract.Evidence{{Scope: q, Kind: "graph", Target: in.Target, ReadPins: []contract.ReadPin{root, child}}, {Scope: q, Kind: "event", Target: in.Target, ReadPins: []contract.ReadPin{root, event}}}}
	h.recordAnswer(false, false)
	data, err := json.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	db := &historyStore{thread: contract.Thread{ID: h.ID, Data: data}}
	i := NewInvestigations(s, db)
	i.Session = s.Session
	sources, err := i.Capture(ctx, u, "local", h.ID)
	if err != nil || len(sources) != 1 {
		t.Fatalf("authorized capture failed %v", err)
	}
	db.saved = knowledge.Memory{ID: uuid.NewString(), Kind: "share", Revision: 1, OwnerID: u.ID, ClusterID: "local", Generation: q.Generation, BindingID: q.BindingID, Audience: knowledge.Audience{Groups: []string{"ops"}}, SourceIDs: []string{h.ID}, Sources: sources, ObservedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour), Content: "Private details"}
	k := i.Knowledge("local")
	check := func(visible bool) {
		t.Helper()
		v, err := i.Detail(ctx, u, "local", h.ID)
		if (err == nil) != visible || (len(v.Messages) > 0) != visible {
			t.Errorf("detail visible=%t: %v", visible, err)
		}
		for _, query := range []string{"", "private"} {
			rows, err := i.History(ctx, u, "local", query)
			if err != nil || (len(rows) > 0) != visible {
				t.Errorf("history query %q visible=%t: %v", query, visible, err)
			}
		}
		frame, _, err := i.NextEvent(ctx, u, "local", h.ID, 0, "")
		if (err == nil) != visible || (frame.Sequence > 0) != visible {
			t.Errorf("frame visible=%t: %v", visible, err)
		}
		team, err := k.Team(ctx, u, h.ID, db.saved.ID, 1)
		if (err == nil) != visible || (team.Share.Content != "") != visible {
			t.Errorf("share visible=%t: %v", visible, err)
		}
		if visible {
			b, _ := json.Marshal(team)
			if strings.Contains(string(b), "replicasets") || strings.Contains(string(b), "stamp") {
				t.Fatal("internal pins exposed")
			}
		}
	}
	check(true)
	// A share owned by a different principal must still impersonate Alice.
	db.saved.OwnerID = "bob"
	db.saved.Sources[0].Scope.ActorID = "bob"
	db.saved.Sources[0].Scope.ReadPrincipal = "bob-k8s"
	check(true)
	revokeDuringList = true
	if _, err := i.Detail(ctx, u, "local", h.ID); !errors.Is(err, contract.ErrNoJob) {
		t.Error("disclosed history despite revoked selection during contributor check")
	}
	revokeDuringList = false
	f.access.Revision = q.AccessRev
	allowed = false
	check(false)
	allowed = true
	f.access.Revision++
	check(false)
	f.access.Revision--
	events := c.dyn.Resource(schema.GroupVersionResource{Version: "v1", Resource: "events"}).Namespace("dev")
	if err := events.Delete(ctx, "stamp", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	add("v1", "Event", "stamp", "e2")
	check(false)
	if err := events.Delete(ctx, "stamp", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	add("v1", "Event", "stamp", "e1")
	rs := c.dyn.Resource(schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "replicasets"}).Namespace("dev")
	if err := rs.Delete(ctx, "set", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	add("apps/v1", "ReplicaSet", "set", "r2")
	check(false)
	// Resume the original live scope. Only the contributing ReplicaSet has
	// changed, so neither expiry nor a failed root read can mask the check.
	live := d.Scope
	live.InvestigationID = h.ID
	if err := s.RecheckRead(ctx, u, live); err != nil {
		t.Fatalf("follow-up root must still be authorized: %v", err)
	}
	h.Sources[0].Scope = live
	for n := range h.Evidence {
		h.Evidence[n].Scope = live
	}
	run := &AgentRun{scope: live, limit: &runLimit{interactive: true, started: time.Now(), deadline: live.ExpiresAt, level: 1}}
	i.active[h.ID] = &investigation{owner: u.ID, session: u.SessionID, cluster: live.ClusterID, lifetime: ctx, parked: true, run: run, deadline: live.ExpiresAt, h: h}
	if err := i.Change(ctx, u, "local", h.ID, InvestigationInput{JobID: h.JobID, Message: "follow up"}, false); !errors.Is(err, contract.ErrDispatchDenied) {
		t.Fatalf("follow-up reused replaced contributor %v", err)
	}
}

func TestHistoryRevocationPins(t *testing.T) {
	root := contract.ReadPin{Target: "apps/v1/deployments/dev/web/uid", Verb: "get"}
	q := contract.Scope{AccessID: uuid.NewString(), Intent: "investigate", ContextTarget: root.Target, Fields: []string{"graph", "event"}}
	get := contract.ReadPin{Target: "core/v1/pods/dev/pod/p1", Verb: "get"}
	list := contract.ReadPin{Target: get.Target, Verb: "list"}
	event := contract.ReadPin{Target: "core/v1/events/dev/stamp/e1", Verb: "list"}
	if !validReadPins(q, "event-unavailable", root.Target, []contract.ReadPin{root}) ||
		validReadPins(q, "event-unavailable", root.Target, []contract.ReadPin{root, event}) ||
		validReadPins(q, "event-unavailable", root.Target, nil) ||
		validReadPins(q, "event", root.Target, []contract.ReadPin{root}) {
		t.Fatal("unavailable events must have only the root pin, real events require a list pin")
	}
	noEvents := q
	noEvents.Fields = []string{"graph"}
	if validReadPins(noEvents, "event-unavailable", root.Target, []contract.ReadPin{root}) {
		t.Fatal("unavailable event allowed without event field")
	}
	if !validReadPins(q, "graph", root.Target, []contract.ReadPin{root, get, list}) {
		t.Fatal("valid graph denied")
	}
	for _, pins := range [][]contract.ReadPin{nil, {get, list}, {root, list}, {root, get}, {root, get, list, list}, {root, {Target: "core/v1/secrets/dev/key/k", Verb: "get"}}, {root, {Target: "core/v1/pods/other/pod/p1", Verb: "get"}, {Target: "core/v1/pods/other/pod/p1", Verb: "list"}}} {
		if validReadPins(q, "graph", root.Target, pins) {
			t.Fatalf("accepted invalid graph %+v", pins)
		}
	}
}

func TestHistoryRevocationPodLogs(t *testing.T) {
	ctx := t.Context()
	s, u, f, _ := readFixture(t)
	const pod = "core/v1/pods/dev/web/uid"
	rule := contract.Policy{Effect: "allow", ActorIDs: []string{u.ID}, Profile: "balanced", Namespaces: []string{"dev"}, Targets: []string{pod},
		Fields: []string{"prompt", "instructions", "output", "logs"}, Tools: []string{"logs"}, ExpiresAt: time.Now().Add(time.Hour)}
	a := contract.Assignment{ID: uuid.NewString(), AgentID: "sre", AgentRev: 1, Model: f.access.Model}
	g := contract.ExportGrant{ID: uuid.NewString(), RouteID: f.row.ID, RouteRev: f.row.Revision, Rules: []contract.Policy{rule}, Assignments: []contract.Assignment{a}}
	f.policy.Grants = []contract.ExportGrant{g}
	client := fake.NewSimpleClientset()
	s.Clients = historyClients{readClients: s.Clients.(readClients), client: client}
	allowed := true
	client.PrependReactor("create", "selfsubjectaccessreviews", func(action ktesting.Action) (bool, runtime.Object, error) {
		r := action.(ktesting.CreateAction).GetObject().(*authorization.SelfSubjectAccessReview)
		want := authorization.ResourceAttributes{Namespace: "dev", Name: "web", Verb: "get", Version: "v1", Resource: "pods", Subresource: "log"}
		if *r.Spec.ResourceAttributes != want {
			t.Fatalf("wrong log permission: %+v", r.Spec.ResourceAttributes)
		}
		r.Status.Allowed = allowed
		return true, r, nil
	})
	d, err := s.Eligible(ctx, u, "local", g.ID, a.ID)
	if err != nil || !d.Allowed || !slices.Contains(d.Scope.Tools, "logs") {
		t.Fatalf("legacy logs grant unavailable: %v", err)
	}
	q := d.Scope
	q.InvestigationID = uuid.NewString()
	h := history{ID: q.InvestigationID, KubernetesUsername: u.KubernetesUsername, Sources: []sourceGrant{{Grant: g.ID, Scope: q}},
		Messages: []contract.Message{{Role: "assistant", Content: "Private answer"}},
		Evidence: []contract.Evidence{{Scope: q, Kind: "logs", Target: pod, Verb: "get", Subresource: "log"}}}
	data, err := json.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	i := NewInvestigations(s, &historyStore{thread: contract.Thread{ID: h.ID, Data: data}})
	i.Session = s.Session
	if v, err := i.Detail(ctx, u, "local", h.ID); err != nil || len(v.Messages) != 1 {
		t.Fatalf("authorized log history: %v", err)
	}
	allowed = false
	if root, err := s.Eligible(ctx, u, "local", g.ID, a.ID); err != nil || !root.Allowed {
		t.Fatalf("Pod GET should remain allowed: %v", err)
	}
	if v, err := i.Detail(ctx, u, "local", h.ID); !errors.Is(err, contract.ErrNoJob) || len(v.Messages)+len(v.Evidence) != 0 || len(client.Actions()) != 2 {
		t.Fatalf("revoked log history disclosed or permission not rechecked: %v", err)
	}
}

func TestHistoryRevocationChat(t *testing.T) {
	ctx := t.Context()
	s, u, f, in := readFixture(t)
	s.Clients = nil
	d, err := s.ResolveRead(ctx, u, "local", in)
	if err != nil || !d.Allowed {
		t.Fatalf("chat: %v", err)
	}
	q := d.Scope
	q.InvestigationID = uuid.NewString()
	i := &Investigations{svc: s, Session: s.Session}
	h := history{ID: q.InvestigationID, KubernetesUsername: u.KubernetesUsername, Sources: []sourceGrant{{Scope: q}}}
	if _, _, err := i.authorize(ctx, h, u.SessionID); err != nil {
		t.Fatal(err)
	}
	for _, mutate := range []func(*history){
		func(h *history) { h.Sources[0].Grant = uuid.NewString() },
		func(h *history) { h.Sources[0].Scope.AssignmentID = uuid.NewString() },
		func(h *history) { h.Sources[0].Scope.AccessRev = 0 },
		func(h *history) { h.Sources[0].Scope.ReadPrincipal = "other" },
		func(h *history) { h.Sources = append(h.Sources, sourceGrant{Grant: uuid.NewString()}) },
		func(h *history) {
			h.Evidence = []contract.Evidence{{Scope: q, Kind: "object", Target: "core/v1/pods/dev/web/uid"}}
		},
		func(h *history) { h.memory = &memoryPin{id: uuid.NewString()} },
	} {
		bad := h
		bad.Sources = slices.Clone(h.Sources)
		mutate(&bad)
		if _, _, err := i.authorize(ctx, bad, u.SessionID); err == nil {
			t.Fatal("chat accepted mixed or malformed sources")
		}
	}
	f.access.Model = "another"
	if _, _, err := i.authorize(ctx, h, u.SessionID); err == nil {
		t.Fatal("chat reused changed model")
	}
}
