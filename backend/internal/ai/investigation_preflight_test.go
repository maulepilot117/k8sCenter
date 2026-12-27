package ai

import (
	"context"
	"testing"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

func TestModelPreflightEnvelope(t *testing.T) {
	q := contract.Scope{RouteID: "route", RouteRev: 2, Model: "meta/muse-glimmer-1.5", AccessID: "818d8138-9d8b-4397-9fe2-89244b6f667b", AccessRev: 3, MaxBytes: 1024}
	cfg := contract.AgentConfig{Instructions: "Investigate"}
	for _, tc := range []struct {
		kind       string
		limit      *int64
		total, out int64
	}{
		{"lm-studio", nil, 4096, 2048},
		{"openai", nil, 4096, 1024},
		{"lm-studio", new(int64(1025)), 1025, 512},
		{"lm-studio", new(int64(8192)), 8192, 4096},
	} {
		m := contract.ModelSnapshot{Model: q.Model, RouteID: q.RouteID, RouteRev: q.RouteRev, ContextLimit: tc.limit}
		model, max, req, err := investigationEnvelope(q, m, cfg, tc.kind)
		if err != nil || !max.ValidMaximum() || max.Tokens() != tc.total || max.OutputTokens != tc.out || req.MaxOutputTokens != tc.out || len(req.Tools) != 0 || len(req.ResponseSchema) != 0 {
			t.Errorf("%s plan = %+v, %v", tc.kind, max, err)
		}
		if model.Streaming != nil || model.ContextLimit != tc.limit || model.Tools != nil || model.StructuredOutput != nil || model.UsageSupport != nil {
			t.Errorf("invented observations %+v", model)
		}
	}
	for _, tc := range []struct {
		id     string
		rev    int64
		stream *bool
		limit  *int64
	}{
		{"", 0, nil, nil},
		{"", 1, nil, nil},
		{"bad", 1, new(true), new(int64(4096))},
		{q.AccessID, 0, nil, nil},
		{q.AccessID, 1, new(false), nil},
		{q.AccessID, 1, nil, new(int64(1))},
	} {
		scope := q
		scope.AccessID, scope.AccessRev = tc.id, tc.rev
		m := contract.ModelSnapshot{Model: q.Model, RouteID: q.RouteID, RouteRev: q.RouteRev, Streaming: tc.stream, ContextLimit: tc.limit}
		if _, _, _, err := investigationEnvelope(scope, m, cfg, "lm-studio"); err == nil {
			t.Errorf("allowed %+v", tc)
		}
	}
}

type preflightLookup struct {
	ConnectionStore
	scope contract.Scope
	model contract.ModelSnapshot
	err   error
}

func (s *preflightLookup) ModelForAccess(_ context.Context, q contract.Scope) (contract.ModelSnapshot, error) {
	s.scope = q
	return s.model, s.err
}

func TestModelPreflightLookup(t *testing.T) {
	q := contract.Scope{ActorID: "actor", ClusterID: "local", RouteID: "route", RouteRev: 1, Model: "exact", AccessID: "818d8138-9d8b-4397-9fe2-89244b6f667b", AccessRev: 2}
	m := contract.ModelSnapshot{RouteID: q.RouteID, RouteRev: q.RouteRev, Model: q.Model}
	store := &preflightLookup{model: m}
	legacy := 0
	i := &Investigations{svc: &Service{Router: &Router{Store: store}}, Model: func(context.Context, string, int64, string) (contract.ModelSnapshot, error) { legacy++; return m, nil }}
	r := &investigation{}
	if got, err := i.modelSnapshot(t.Context(), r, q); err != nil || got != m || !contract.SameScope(store.scope, q) {
		t.Fatalf("scoped lookup: %+v %v", got, err)
	}
	deny := func(scope contract.Scope) {
		t.Helper()
		if _, err := i.modelSnapshot(t.Context(), r, scope); err == nil {
			t.Errorf("accepted %+v", scope)
		}
	}
	store.model.Model = "different"
	deny(q)
	store.model = m
	store.model.RouteID = "different"
	deny(q)
	store.model = m
	store.model.RouteRev++
	deny(q)
	store.model = m
	store.err = contract.ErrDispatchDenied
	deny(q)
	store.err = nil
	r.launchContext, r.launchPlanning = new(int64(2048)), 512
	store.model.ContextLimit, store.model.PlanningLimit = new(int64(1024)), 256
	if got, err := i.modelSnapshot(t.Context(), r, q); err != nil || got != store.model {
		t.Fatalf("lost lower live limits: %+v %v", got, err)
	}
	bad := q
	bad.AccessID = ""
	deny(bad)
	bad = q
	bad.AccessRev = 0
	deny(bad)
	bad = q
	bad.AssignmentID = "assignment"
	deny(bad)
	i.svc.Router.Store = nil
	deny(q)
	if legacy != 0 {
		t.Fatal("fell back to legacy model lookup")
	}
	q.AccessID, q.AccessRev = "", 0
	if _, err := i.modelSnapshot(t.Context(), r, q); err != nil || legacy != 1 {
		t.Fatal("legacy lookup missing")
	}
}

func TestModelPreflightPartial(t *testing.T) {
	q := contract.Scope{RouteID: "route", RouteRev: 1, Model: "model", AccessID: "818d8138-9d8b-4397-9fe2-89244b6f667b", AccessRev: 1, MaxBytes: 4096}
	for _, tc := range []struct {
		known         *int64
		partial, want int64
	}{
		{nil, 512, 512}, {new(int64(256)), 512, 256}, {new(int64(8192)), 512, 512}, {nil, 9000, 4096},
	} {
		m := contract.ModelSnapshot{RouteID: q.RouteID, RouteRev: q.RouteRev, Model: q.Model, ContextLimit: tc.known, PlanningLimit: tc.partial}
		model, max, req, err := investigationEnvelope(q, m, contract.AgentConfig{Instructions: "Investigate"}, "anthropic")
		if err != nil || max.Tokens() != tc.want || req.MaxOutputTokens != min(int64(1024), tc.want/2) || model.ContextLimit != tc.known || model.InvestigationContext(q) != tc.want {
			t.Errorf("planning limit %d: %v %+v", tc.partial, err, max)
		}
	}
}
