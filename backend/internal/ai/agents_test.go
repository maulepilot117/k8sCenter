package ai

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
)

type fakeRunFence struct {
	q     contract.Scope
	end   time.Time
	level int
}
type testAgentStore struct {
	agentRunStore
	mu   sync.Mutex
	runs map[[2]string]fakeRunFence
}

func (s *testAgentStore) SetAgentRun(_ context.Context, q contract.Scope, prior string, end time.Time, level int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.runs == nil {
		s.runs = make(map[[2]string]fakeRunFence)
	}
	key := [2]string{q.ActorID, q.InvestigationID}
	if s.runs[key].q.AgentPin != prior {
		return contract.ErrConflict
	}
	s.runs[key] = fakeRunFence{cloneScope(q), end, level}
	return nil
}
func (s *testAgentStore) ExpireAgentRun(ctx context.Context, q contract.Scope) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := [2]string{q.ActorID, q.InvestigationID}
	if f := s.runs[key]; contract.SameScope(q, f.q) {
		f.end = time.Now()
		s.runs[key] = f
	}
	return ctx.Err()
}

func (s *testAgentStore) CheckAgentRun(_ context.Context, q contract.Scope) (time.Time, int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f := s.runs[[2]string{q.ActorID, q.InvestigationID}]
	if !contract.SameScope(q, f.q) || !f.end.After(time.Now()) {
		return time.Time{}, 0, contract.ErrDispatchDenied
	}
	return f.end, f.level, nil
}

type agentRunStore map[string][]AgentRevision

func (s agentRunStore) Agent(_ context.Context, id string, rev int64) (AgentRevision, error) {
	rows := s[id]
	if rev == 0 {
		rev = int64(len(rows))
	}
	if rev < 1 || rev > int64(len(rows)) {
		return AgentRevision{}, contract.ErrAgentNotFound
	}
	return rows[rev-1], nil
}
func (s agentRunStore) SaveAgent(_ context.Context, a AgentRevision, expected int64, _ contract.Scope) (AgentRevision, error) {
	if int64(len(s[a.ID])) != expected {
		return AgentRevision{}, contract.ErrConflict
	}
	s[a.ID] = append(s[a.ID], a)
	return a, nil
}
func (s agentRunStore) Agents(context.Context, string, int, int64) ([]AgentRevision, error) {
	return nil, nil
}

func TestAIAgentCeiling(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC()
	store := &testAgentStore{agentRunStore: agentRunStore{}}
	reg := &Registry{Store: store, Tools: NativeTools(), ActorID: "admin", Validate: func(context.Context, AgentRevision) (contract.Scope, error) { return contract.Scope{}, nil }}
	event := ToolRef{ID: "events", Version: 1}
	cfg := contract.AgentConfig{
		Name: "Payments rollout reviewer", Description: "Staging only",
		Instructions: "Compare intended changes to live dependencies. Link evidence and list missing sources.",
		ClusterID:    "staging", BindingID: uuid.NewString(), RouteID: uuid.NewString(), RouteRev: 1, Model: "reasoning", Profile: "balanced",
		Groups: []string{"payments-operators"}, Namespaces: []string{"payments"}, Fields: []string{"event", "graph", "diff", "status"},
		Tools:    []ToolRef{{ID: "deployment-status", Version: 1}, event, {ID: "dependency-graph", Version: 1}, {ID: "sanitized-diff", Version: 1}},
		MaxLevel: 2, MaxCalls: 6, MaxSeconds: 120, MaxBytes: 4096,
	}
	publish := func(id string, c contract.AgentConfig, rev int64) AgentRevision {
		t.Helper()
		a, err := reg.Publish(ctx, AgentRevision{ID: id, OperationID: uuid.NewString(), Config: c}, rev)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	id := uuid.NewString()
	a := publish(id, cfg, 0)
	invalid := cfg
	invalid.MaxLevel = 4
	if _, err := reg.Publish(ctx, AgentRevision{ID: id, OperationID: uuid.NewString(), Config: invalid}, 1); err == nil {
		t.Fatal("published level four")
	}
	target := "apps/v1/deployments/payments/api/uid"
	s := contract.Scope{
		ActorID: "alice", SessionID: "session", InvestigationID: uuid.NewString(), ClusterID: cfg.ClusterID, Generation: "staging-1", BindingID: cfg.BindingID,
		RouteID: cfg.RouteID, RouteRev: 1, Model: cfg.Model, AgentID: a.ID, AgentRev: a.Revision, PolicyRev: 1, Profile: cfg.Profile,
		Namespaces: cfg.Namespaces, Targets: []string{target}, Tools: []string{event.ID}, Fields: []string{"event"},
		Since: now.Add(-time.Hour), Until: now, ExpiresAt: now.Add(time.Hour), MaxBytes: cfg.MaxBytes,
	}
	user := &auth.User{ID: s.ActorID, SessionID: s.SessionID, KubernetesGroups: cfg.Groups}
	check := func(_ context.Context, q contract.Scope) (contract.Decision, error) {
		q.Groups = user.KubernetesGroups
		return contract.Decision{Allowed: true, Scope: q, Level: 3}, nil
	}
	run, err := reg.Pin(ctx, s, check)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = run.Call(ctx, event, target); !errors.Is(err, contract.ErrDispatchDenied) {
		t.Fatal("unregistered collector", err)
	}
	var calls atomic.Int32
	var revokeDuringCollection bool
	for i := range reg.Tools {
		if reg.Tools[i].ID == event.ID {
			reg.Tools[i].Collect = func(ctx context.Context, q contract.Scope, target string) (Source, error) {
				end, ok := ctx.Deadline()
				if !ok || end.After(time.Now().Add(10*time.Second)) {
					t.Error("missing collector timeout")
				}
				calls.Add(1)
				if revokeDuringCollection {
					user.KubernetesGroups = nil
				}
				return Source{Scope: q, Target: target, Verb: "get", Kind: "event", ObservedAt: now, Complete: true, Raw: []byte(`{"target":"` + target + `","type":"Normal","reason":"Started","count":1}`)}, nil
			}
		}
	}
	cfg.MaxCalls = 20
	cfg.MaxSeconds = 600
	cfg.MaxLevel = 3
	publish(id, cfg, 1)
	if _, err = run.Call(ctx, event, target); err != nil {
		t.Fatal(err)
	}
	if len(run.evidenceIDs) != 1 || run.limit.bytes == 0 {
		t.Fatal("unaccounted evidence")
	}
	priorBytes := run.limit.bytes
	run.approvals = []string{"consent"}
	run.privateMemory = []string{"private"}
	next := s
	next.AgentID = publish(uuid.NewString(), cfg, 0).ID
	if _, err = run.Handoff(ctx, nil, next); err == nil {
		t.Fatal("model switched agent")
	}
	switches := make(chan *AgentRun, 2)
	for range 2 {
		go func() { active, _ := run.Handoff(ctx, user, next); switches <- active }()
	}
	switched, rival := <-switches, <-switches
	if switched == nil {
		switched, rival = rival, switched
	}
	if switched == nil || rival != nil || switched.Scope().AgentPin == run.Scope().AgentPin {
		t.Fatal("handoff was not exclusive")
	}
	if _, err = run.Call(ctx, event, target); err == nil {
		t.Fatal("stale agent handle")
	}
	if len(switched.evidenceIDs) != 0 || switched.limit.bytes != priorBytes || len(run.approvals) > 0 || len(run.privateMemory) > 0 {
		t.Fatal("handoff inherited state or reset byte budget")
	}
	if switched.limit.level != 2 || switched.limit.deadline.After(now.Add(121*time.Second)) || len(switched.approvals) != 0 || len(switched.privateMemory) != 0 {
		t.Fatal("handoff widened authority, extended budget or inherited private data")
	}
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			if _, err := switched.Call(ctx, event, target); err != nil && !errors.Is(err, contract.ErrBudgetExceeded) {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if calls.Load() != 6 {
		t.Fatalf("calls=%d", calls.Load())
	}
	if _, err := reg.Pin(ctx, s, check); err == nil {
		t.Fatal("duplicate pin reset investigation budget")
	}
	s.InvestigationID = uuid.NewString()
	revoked, err := reg.Pin(ctx, s, check)
	if err != nil {
		t.Fatal(err)
	}
	s.InvestigationID = uuid.NewString()
	lostGroup, err := reg.Pin(ctx, s, check)
	if err != nil {
		t.Fatal(err)
	}
	lostGroup.approvals = []string{"pending"}
	user.KubernetesGroups = nil
	if _, err = lostGroup.Call(ctx, event, target); err == nil || len(lostGroup.approvals) != 0 {
		t.Fatal("retained authority after access revocation")
	}
	user.KubernetesGroups = cfg.Groups
	if _, err = lostGroup.Call(ctx, event, target); err == nil {
		t.Fatal("revoked handle resumed")
	}
	if _, _, err = store.CheckAgentRun(ctx, lostGroup.Scope()); !errors.Is(err, contract.ErrDispatchDenied) {
		t.Fatal("revoked generation resumed", err)
	}
	s.InvestigationID = uuid.NewString()
	late, err := reg.Pin(ctx, s, check)
	if err != nil {
		t.Fatal(err)
	}
	revokeDuringCollection = true
	calls.Store(0) // Independent investigation.
	if e, err := late.Call(ctx, event, target); !errors.Is(err, contract.ErrDispatchDenied) || e.ID != "" || calls.Load() != 1 {
		t.Fatal("late denial released evidence", err)
	}
	revokeDuringCollection = false
	user.KubernetesGroups = cfg.Groups
	if _, _, err = store.CheckAgentRun(ctx, late.Scope()); !errors.Is(err, contract.ErrDispatchDenied) {
		t.Fatal("late denial left generation live", err)
	}
	if _, err = reg.Disable(ctx, AgentRevision{ID: id, OperationID: uuid.NewString()}, 2); err != nil {
		t.Fatal(err)
	}
	if _, err = revoked.Call(ctx, event, target); err == nil || calls.Load() != 1 {
		t.Fatal("disabled agent executed")
	}
}

func TestAIAgentConfiguration(t *testing.T) {
	r := Registry{Tools: NativeTools()}
	ref := ToolRef{ID: "deployment-status", Version: 1}
	cfg := contract.AgentConfig{
		Name: "Reviewer", Description: "Test", Instructions: "Explain status.\nCite evidence.",
		ClusterID: "staging", BindingID: uuid.NewString(), RouteID: uuid.NewString(), RouteRev: 1, Model: "reasoning", Profile: "balanced",
		ActorIDs: []string{"alice"}, Namespaces: []string{"payments"}, Fields: []string{"status"}, Tools: []ToolRef{ref},
		MaxLevel: 1, MaxCalls: 6, MaxSeconds: 120, MaxBytes: 4096,
	}
	if err := r.ValidateConfig(cfg); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*contract.AgentConfig){
		"unknown version":    func(c *contract.AgentConfig) { c.Tools = []ToolRef{{ID: ref.ID, Version: 2}} },
		"duplicate tool":     func(c *contract.AgentConfig) { c.Tools = []ToolRef{ref, ref} },
		"unknown field":      func(c *contract.AgentConfig) { c.Fields = []string{"status", "secret"} },
		"no matching field":  func(c *contract.AgentConfig) { c.Fields = []string{"metadata"} },
		"restricted logs":    func(c *contract.AgentConfig) { c.Fields = []string{"status", "logs"}; c.Profile = "restricted" },
		"persistent memory":  func(c *contract.AgentConfig) { c.MemorySources = []string{"personal"} },
		"blank audience":     func(c *contract.AgentConfig) { c.ActorIDs = nil },
		"control character":  func(c *contract.AgentConfig) { c.Model = "m\nother" },
		"no budget":          func(c *contract.AgentConfig) { c.MaxCalls = 0 },
		"unbounded deadline": func(c *contract.AgentConfig) { c.MaxSeconds = 1 << 30 },
	} {
		c := cfg
		change(&c)
		if !errors.Is(r.ValidateConfig(c), contract.ErrInvalidAgent) {
			t.Error(name)
		}
	}
	r.Tools[0].Effect = "write"
	if r.ValidateConfig(cfg) == nil {
		t.Fatal("accepted catalog drift")
	}
	r.Tools = nil
	if r.ValidateConfig(cfg) == nil {
		t.Fatal("missing tool catalog")
	}
}
