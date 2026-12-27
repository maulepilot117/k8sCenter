package ai

import (
	"bytes"
	"context"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
)

func TestChatWithoutTargetProjection(t *testing.T) {
	s, u, _, in := readFixture(t)
	s.Clients = nil
	d, err := s.ResolveRead(t.Context(), u, "local", in)
	if err != nil || !d.Allowed {
		t.Fatalf("chat denied: %v", err)
	}
	q := d.Scope
	src := Source{Scope: q, Kind: "prompt", Verb: "read", Complete: true, Raw: []byte("What is a Deployment?"), ObservedAt: time.Now()}
	if _, err := Project(d, src); err != nil {
		t.Fatalf("chat prompt: %v", err)
	}
	for _, change := range []func(*Source){
		func(s *Source) {
			s.Contributors = []Evidence{{ID: uuid.NewString(), Available: true, Scope: q, ObservedAt: s.ObservedAt}}
		},
		func(s *Source) { s.Kind = "memory" }, func(s *Source) { s.Kind = "object"; s.Raw = []byte(projectionPod) },
		func(s *Source) { s.ReadPins = []contract.ReadPin{{Target: "core/v1/pods/dev/web/uid", Verb: "get"}} },
		func(s *Source) { s.Target = "core/v1/pods/dev/web/uid" },
	} {
		bad := src
		change(&bad)
		if _, err := Project(d, bad); err == nil {
			t.Fatal("chat accepted cluster or memory data")
		}
	}
	for _, change := range []func(*contract.Scope){
		func(s *contract.Scope) { s.AccessID = "" }, func(s *contract.Scope) { s.ReadPrincipal = "" }, func(s *contract.Scope) { s.AssignmentID = uuid.NewString() },
		func(s *contract.Scope) { s.Intent = "" }, func(s *contract.Scope) { s.Tools = []string{"metadata"} }, func(s *contract.Scope) { s.Fields = append(slices.Clone(s.Fields), "logs") },
		func(s *contract.Scope) { s.AgentID = "sre" }, func(s *contract.Scope) { s.Namespaces = []string{"dev"} },
	} {
		bad := q
		change(&bad)
		if validScope(bad, time.Now()) {
			t.Fatalf("accepted non-chat shape: %+v", bad)
		}
	}
	if (contract.Consent{GrantID: uuid.NewString(), Scope: contract.Scope{ReadPrincipal: "alice"}}).GrantBacked() {
		t.Fatal("accepted mixed authority")
	}
	if _, max, req, err := investigationEnvelope(q, contract.ModelSnapshot{RouteID: q.RouteID, RouteRev: q.RouteRev, Model: q.Model}, contract.AgentConfig{Instructions: "Answer the question."}, "openai"); err != nil || !max.ValidMaximum() || len(req.EvidenceIDs) != 0 || len(req.Tools) != 0 {
		t.Fatalf("implicit chat evidence or invalid envelope: %v", err)
	}
}

func TestScopedReadCollectionFence(t *testing.T) {
	s, u, f, in := readFixture(t)
	in.Intent, in.Generation, in.Target = "investigate", "local", "core/v1/pods/dev/web/uid"
	ctx := auth.ContextWithUser(t.Context(), u)
	d, err := s.ResolveRead(ctx, u, "local", in)
	if err != nil || !d.Allowed {
		t.Fatalf("scoped read denied: %v", err)
	}
	a, _ := contract.BuiltinAgent("sre")
	reg := &Registry{Store: &testAgentStore{agentRunStore: agentRunStore{a.ID: {a}}}, Tools: NativeTools()}
	s.Agents = reg
	i := &Investigations{svc: s, Session: s.Session}
	q := d.Scope
	q.InvestigationID = uuid.NewString()
	if _, err := reg.Pin(ctx, q, i.check("")); err == nil {
		t.Fatal("background pin allowed model access")
	}
	run, err := reg.pin(ctx, q, i.check(""), true)
	if err != nil {
		t.Fatal(err)
	}
	q = run.Scope()
	graph := ToolRef{ID: "dependency-graph", Version: 2}
	tool, ok := reg.catalogTool(graph)
	if !ok || !slices.Equal(tool.Verbs, []string{"get", "list"}) {
		t.Fatal("missing scoped graph contract")
	}
	old, _ := reg.catalogTool(ToolRef{ID: graph.ID, Version: 1})
	if !slices.Equal(old.Verbs, []string{"get"}) {
		t.Fatal("legacy graph expanded")
	}
	for _, ref := range []ToolRef{{ID: "events", Version: 2}, graph, {ID: "metadata", Version: 1}} {
		if _, decision, err := s.AuthorizeCollection(ctx, q, ref); err != nil || !decision.Allowed {
			t.Fatalf("authorized tool %v denied: %v", ref, err)
		}
	}
	for _, ref := range []ToolRef{{ID: "events", Version: 1}, {ID: "dependency-graph", Version: 1}, {ID: "logs", Version: 1}} {
		if _, _, err := s.AuthorizeCollection(ctx, q, ref); err == nil {
			t.Fatalf("unexpected tool %v", ref)
		}
	}
	f.access.Revision++
	if _, _, err := s.AuthorizeCollection(ctx, q, graph); err == nil {
		t.Fatal("stale selection reused")
	}
	if _, err := i.check("")(ctx, q); err == nil {
		t.Fatal("run retained access after revocation")
	}
}

func TestScopedReadProjection(t *testing.T) {
	s, u, _, in := readFixture(t)
	in.Intent, in.Generation, in.Target = "investigate", "local", "core/v1/pods/dev/web/uid"
	d, err := s.ResolveRead(t.Context(), u, "local", in)
	if err != nil || !d.Allowed {
		t.Fatalf("scoped read denied: %v", err)
	}
	tool, _ := (&Registry{Tools: NativeTools()}).catalogTool(ToolRef{ID: "metadata", Version: 1})
	src := Source{Scope: d.Scope, Target: in.Target, Verb: "get", Kind: "object", Complete: true, ObservedAt: time.Now(), Raw: bytes.ReplaceAll([]byte(projectionPod), []byte("uid1"), []byte("uid"))}
	if _, err := ProjectTool(d, tool, src, 4096); err == nil {
		t.Fatal("untracked source accepted")
	}
	src.ReadPins = []contract.ReadPin{{Target: in.Target, Verb: "get"}}
	e, err := ProjectTool(d, tool, src, 4096)
	if err != nil || !slices.Equal(e.ReadPins, src.ReadPins) || !contract.SameScope(e.Scope, d.Scope) || bytes.Contains(e.Sanitized, []byte("sentinel")) || bytes.Contains(e.Sanitized, []byte("status")) {
		t.Fatalf("unsafe projection: %s %v", e.Sanitized, err)
	}
	src.ReadPins[0].Target = "changed"
	if e.ReadPins[0].Target != in.Target {
		t.Fatal("mutable provenance")
	}
	src.ReadPins[0].Target = in.Target
	src.Kind = "graph"
	src.Raw = []byte(`{"target":"core/v1/pods/dev/web/uid","nodeCount":2,"edgeCount":1}`)
	tool, _ = (&Registry{Tools: NativeTools()}).catalogTool(ToolRef{ID: "dependency-graph", Version: 2})
	if _, err := ProjectTool(d, tool, src, 4096); err == nil {
		t.Fatal("accepted counts for an untracked contributor")
	}
}

func TestScopedReadLegacySelector(t *testing.T) {
	i := &Investigations{}
	u := &auth.User{ID: "user"}
	for _, in := range []InvestigationInput{{AccessID: uuid.NewString()}, {AccessRev: 1}} {
		in.GrantID = uuid.NewString()
		if _, err := i.launch(t.Context(), u, "local", uuid.NewString(), in); err != contract.ErrDispatchDenied {
			t.Fatalf("legacy launch accepted mixed selector: %v", err)
		}
		if err := i.Change(t.Context(), u, "local", "missing", in, false); err != contract.ErrDispatchDenied {
			t.Fatalf("legacy follow-up accepted mixed selector: %v", err)
		}
	}
}

func TestScopedReadOptionalEvents(t *testing.T) {
	s, u, f, in := readFixture(t)
	in.Intent, in.Generation, in.Target = "investigate", "local", "core/v1/pods/dev/web/uid"
	ctx := auth.ContextWithUser(t.Context(), u)
	d, err := s.ResolveRead(ctx, u, "local", in)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := contract.BuiltinAgent("sre")
	tools := NativeTools()
	for n, tool := range tools {
		if tool.ID == "events" && tool.Version == 2 {
			tools[n].Collect = func(_ context.Context, q contract.Scope, target string) (Source, error) {
				return Source{Scope: q, Kind: "event", Target: target, Verb: "get", ObservedAt: time.Now(), ReadPins: []contract.ReadPin{{Target: target, Verb: "get"}}}, nil
			}
		}
	}
	s.Agents = &Registry{Store: &testAgentStore{agentRunStore: agentRunStore{a.ID: {a}}}, Tools: tools}
	i := &Investigations{svc: s, Session: s.Session}
	q := d.Scope
	q.InvestigationID = uuid.NewString()
	run, err := s.Agents.pin(ctx, q, i.check(""), true)
	if err != nil {
		t.Fatal(err)
	}
	q = run.Scope()
	r := &investigation{run: run, session: u.SessionID, h: history{ID: q.InvestigationID, KubernetesUsername: u.KubernetesUsername, Sources: []sourceGrant{{Scope: q}}},
		pending: []contract.ToolProposal{{Name: "events", Arguments: []byte(`{"target":"core/v1/pods/dev/web/uid"}`)}}}
	// This fixture has no transport. Collection must finish before model lookup.
	if err := i.collect(ctx, r); err != contract.ErrDispatchDenied || len(r.h.Evidence) != 1 || len(r.pending) != 0 || !r.collected[toolRead{"events", in.Target}] {
		t.Fatalf("optional event aborted collection: %v, %d evidence, %d pending", err, len(r.h.Evidence), len(r.pending))
	}
	e := r.h.Evidence[0]
	if e.Kind != "event-unavailable" || !e.Available || !e.Incomplete || string(e.Sanitized) != `{"status":"unavailable"}` || len(e.ReadPins) != 1 {
		t.Fatalf("unexpected marker: %+v", e)
	}
	if _, _, err := i.authorize(ctx, r.h, u.SessionID); err != nil {
		t.Fatal(err)
	}
	f.access.Revision++
	if _, _, err := i.authorize(ctx, r.h, u.SessionID); err == nil {
		t.Fatal("stale access replayed incomplete result")
	}
}
