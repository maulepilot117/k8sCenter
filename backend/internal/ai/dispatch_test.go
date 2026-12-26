package ai

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/k8s"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
)

// The fake checks the store's atomic first-use and replay conditions. It
// deliberately knows nothing about session, RBAC, agent or route changes.
type recordingDispatch struct {
	consent                contract.Consent
	stopped                atomic.Bool
	begins, calls          int
	attemptID, stopID      string
	asyncCheck             func(context.Context)
	skipPreflight          bool
	outcome                string
	usage                  contract.Usage
	afterBegin, beforeWire func()
	stream                 func(context.Context, func(contract.Delta) error) error
}

func (s *recordingDispatch) SaveConsent(_ context.Context, c contract.Consent) error {
	s.consent = c
	return nil
}
func (s *recordingDispatch) LoadConsent(_ context.Context, actor, id string) (contract.Consent, error) {
	if s.stopped.Load() || s.consent.ID != id || s.consent.Scope.ActorID != actor {
		return contract.Consent{}, contract.ErrConsentRequired
	}
	return s.consent, nil
}
func (s *recordingDispatch) StopConsent(_ context.Context, actor, session, cluster, investigation, operationID string) error {
	q := s.consent.Scope
	if q.ActorID != actor || q.SessionID != session || q.ClusterID != cluster || q.InvestigationID != investigation {
		return contract.ErrDispatchDenied
	}
	s.stopID = operationID
	s.stopped.Store(true)
	return nil
}
func (s *recordingDispatch) BeginDispatch(_ context.Context, _ contract.Lease, a contract.DispatchAttempt) error {
	if s.begins == 0 && a.Digest != s.consent.Digest || s.begins > 0 && s.consent.Strict {
		return contract.ErrConsentRequired
	}
	s.attemptID = a.AttemptID
	s.begins++
	if s.afterBegin != nil {
		s.afterBegin()
	}
	return nil
}
func (s *recordingDispatch) CheckDispatch(context.Context, contract.Lease, contract.DispatchAttempt) error {
	if s.stopped.Load() {
		return contract.ErrDispatchDenied
	}
	return nil
}
func (s *recordingDispatch) EndDispatch(_ context.Context, _ contract.Lease, _ contract.DispatchAttempt, u contract.Usage, outcome string) error {
	s.outcome, s.usage = outcome, u
	return nil
}

type recordingTransfer struct {
	store   *recordingDispatch
	payload [32]byte
}

func (r recordingTransfer) Digest() [32]byte { return r.payload }
func (r recordingTransfer) Stream(ctx context.Context, emit func(contract.Delta) error) (contract.Usage, error) {
	if r.store.beforeWire != nil {
		r.store.beforeWire()
	}
	if r.store.asyncCheck != nil {
		r.store.asyncCheck(ctx)
		return contract.Usage{}, context.Canceled
	}
	if r.store.skipPreflight {
		return contract.Usage{BytesKnown: true, Bytes: 24}, nil
	}
	if err := BeforeTransfer(ctx); err != nil {
		return contract.Usage{}, err
	}
	r.store.calls++
	var err error
	if r.store.stream != nil {
		err = r.store.stream(ctx, emit)
	}
	return contract.Usage{BytesKnown: true, Bytes: 24}, err
}

type dispatchClients struct {
	k8s.ClusterClients
	dyn dynamic.Interface
}

func (c dispatchClients) TargetSchemaFor(context.Context, string, string, []string) (*k8s.TargetSchema, error) {
	return &k8s.TargetSchema{ClusterID: "local", Generation: "local"}, nil
}
func (c dispatchClients) DynamicClientForCluster(context.Context, string, string, []string) (dynamic.Interface, error) {
	return c.dyn, nil
}

func TestAITransferBoundary(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Microsecond)
	s := contract.Scope{AgentPin: uuid.NewString(), ActorID: "alice", SessionID: "session", InvestigationID: uuid.NewString(), ClusterID: "local", Generation: "local", BindingID: uuid.NewString(), PolicyRev: 1,
		RouteID: uuid.NewString(), RouteRev: 1, AgentID: uuid.NewString(), AgentRev: 1, Model: "m", Profile: "balanced", Namespaces: []string{"dev"}, Targets: []string{"core/v1/pods/dev/web/uid"}, Fields: []string{"status"}, Tools: []string{"deployment-status"},
		Since: now.Add(-time.Hour), Until: now, ExpiresAt: now.Add(time.Hour), MaxBytes: 4096}
	q := contract.Request{Scope: s, Messages: []contract.Message{{Role: "user", Content: "what changed?"}}, EvidenceIDs: []string{"e1"}, MaxOutputTokens: 128}
	lease := contract.Lease{JobID: uuid.NewString(), WorkerID: "w", Epoch: 1, ExpiresAt: now.Add(25 * time.Second)}
	grantID := uuid.NewString()
	digest := func(q contract.Request) [32]byte { b, _ := json.Marshal(q); return sha256.Sum256(b) }
	emit := func(contract.Delta) error { return nil }
	fixture := func(strict bool) (*Dispatcher, *recordingDispatch, *routeFixture) {
		rule := contract.Policy{Effect: "allow", Groups: []string{"ops"}, Profile: s.Profile, Namespaces: s.Namespaces, Targets: s.Targets, Fields: []string{"status", "logs"}, Tools: s.Tools, Strict: strict, ExpiresAt: s.ExpiresAt}
		grant := contract.ExportGrant{ID: grantID, RouteID: s.RouteID, RouteRev: 1, AgentID: s.AgentID, AgentRev: 1, Model: s.Model, Rules: []contract.Policy{rule}}
		f := &routeFixture{policy: contract.PolicySet{ClusterID: s.ClusterID, Generation: s.Generation, BindingID: s.BindingID, Revision: 1, Grants: []contract.ExportGrant{grant}},
			row: contract.Connection{ID: s.RouteID, Revision: 1, OwnerID: s.ActorID, TemplateID: uuid.NewString(), TemplateRev: 1, Kind: "openai", Endpoint: "https://gateway.example/api", HasCredential: true}}
		pod := &unstructured.Unstructured{Object: map[string]any{"kind": "Pod", "apiVersion": "v1", "metadata": map[string]any{"namespace": "dev", "name": "web", "uid": "uid"}}}
		svc := &Service{Store: f, Router: &Router{Store: f, Policies: f, Destinations: &DestinationPolicy{}}, Clients: dispatchClients{dyn: dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), pod)}}
		cfg := contract.AgentConfig{
			Name: "Test reviewer", Description: "Synthetic agent", Instructions: "Explain status",
			ClusterID: s.ClusterID, BindingID: s.BindingID, RouteID: s.RouteID, RouteRev: s.RouteRev,
			Model: s.Model, Profile: s.Profile, Namespaces: s.Namespaces, Fields: rule.Fields, Groups: []string{"ops"},
			Tools: []ToolRef{{ID: "deployment-status", Version: 1}}, MaxLevel: 1, MaxCalls: 6, MaxBytes: s.MaxBytes, MaxSeconds: 900,
		}
		agents := &testAgentStore{agentRunStore: agentRunStore{s.AgentID: {{ID: s.AgentID, Revision: 1, ActiveRev: 1, State: "published", Config: cfg}}}}
		if err := agents.SetAgentRun(ctx, s, "", now.Add(15*time.Minute), 1); err != nil {
			t.Fatal(err)
		}
		svc.Agents = &Registry{Store: agents, Tools: NativeTools()}
		store := &recordingDispatch{}
		d := &Dispatcher{PreviewedAt: now, ConsentID: uuid.NewString(), Purpose: "investigation", Store: store, Service: svc, Maximum: contract.Usage{BytesKnown: true, Bytes: 4096, InputKnown: true, InputTokens: 256, OutputKnown: true, OutputTokens: 128},
			Authorize: func(_ context.Context, r contract.Request) (*auth.User, time.Time, error) {
				if r.Scope.AgentID != s.AgentID || r.Scope.AgentRev != 1 {
					return nil, time.Time{}, contract.ErrDispatchDenied
				}
				return &auth.User{ID: s.ActorID, SessionID: s.SessionID, KubernetesUsername: "alice", KubernetesGroups: []string{"ops"}}, now.Add(10 * time.Minute), nil
			},
			Prepare: func(_ Route, decision contract.Decision, r contract.Request, _ contract.Usage) (PreparedTransfer, error) {
				if !decision.Allowed || !contract.SameScope(decision.Scope, r.Scope) || len(r.Scope.Groups) != 1 || r.Scope.Groups[0] != "ops" {
					return nil, contract.ErrDispatchDenied
				}
				return recordingTransfer{store, digest(r)}, nil
			}}
		return d, store, f
	}
	approve := func(t *testing.T, d *Dispatcher) {
		t.Helper()
		c, err := d.Approve(ctx, d.ConsentID, lease.JobID, grantID, q, digest(q))
		if err != nil || !c.ExpiresAt.Equal(now.Add(10*time.Minute)) || len(c.Scope.Groups) != 0 {
			t.Fatalf("approval expiry or groups: %v, %v", c, err)
		}
	}
	reject := func(t *testing.T, d *Dispatcher, r contract.Request) {
		t.Helper()
		if _, err := d.Send(ctx, lease, r, emit); err == nil {
			t.Fatal("unexpected dispatch")
		}
	}

	d, store, f := fixture(false)
	approve(t, d)
	f.policy.BindingID = uuid.NewString()
	reject(t, d, q)
	f.policy.Grants = nil
	reject(t, d, q)
	newClusterCalls := store.calls

	d, store, _ = fixture(false)
	approve(t, d)
	for _, prompt := range []string{"what changed?", "explain the rollout"} {
		follow := q
		follow.Messages = []contract.Message{{Role: "user", Content: prompt}}
		if _, err := d.Send(ctx, lease, follow, emit); err != nil || store.outcome != "success" {
			t.Fatalf("follow-up: %v, %s", err, store.outcome)
		}
	}
	inScopeCalls := store.calls
	for _, change := range []func(*contract.Scope){
		func(v *contract.Scope) { v.Fields = append(v.Fields, "logs") }, func(v *contract.Scope) { v.Since = v.Since.Add(-time.Hour) },
		func(v *contract.Scope) { v.AgentRev++ }, func(v *contract.Scope) { v.RouteRev++ }, func(v *contract.Scope) { v.SessionID = "other" },
		func(v *contract.Scope) { v.InvestigationID = "other" }, func(v *contract.Scope) { v.MaxBytes++ },
	} {
		expanded := q
		expanded.Scope = cloneScope(s)
		change(&expanded.Scope)
		reject(t, d, expanded)
	}
	expansionCalls := store.calls - inScopeCalls

	d, store, f = fixture(false)
	approve(t, d)
	f.policy.Grants[0].Rules[0].Strict = true
	reject(t, d, q)
	f.policy.Revision++
	reject(t, d, q)
	if store.calls != 0 {
		t.Fatal("policy change ignored")
	}

	d, store, _ = fixture(true)
	approve(t, d)
	changed := q
	changed.Messages = []contract.Message{{Role: "user", Content: "changed"}}
	reject(t, d, changed)
	if store.calls != 0 || store.begins != 0 {
		t.Fatal("strict approval used on wrong body")
	}
	store.stream = func(context.Context, func(contract.Delta) error) error {
		return errors.New("sensitive provider failure")
	}
	if _, err := d.Send(ctx, lease, q, emit); !errors.Is(err, ErrProviderAttempt) || store.outcome != "uncertain" || store.usage != (contract.Usage{}) || store.calls != 1 {
		t.Fatalf("lost response: %v, %s, %v", err, store.outcome, store.usage)
	}
	reject(t, d, q)
	strictRetries := store.calls - 1
	if newClusterCalls != 0 || inScopeCalls != 2 || expansionCalls != 0 || strictRetries != 0 {
		t.Fatalf("new=%d inScope=%d expansion=%d retries=%d", newClusterCalls, inScopeCalls, expansionCalls, strictRetries)
	}

	t.Run("stable backend attempt and mandatory preflight", func(t *testing.T) {
		d, store, _ := fixture(false)
		approve(t, d)
		d.AttemptID = "bad"
		reject(t, d, q)
		if store.begins != 0 {
			t.Fatal("accepted malformed attempt")
		}
		d.AttemptID = uuid.NewString()
		if _, err := d.Send(ctx, lease, q, emit); err != nil || store.attemptID != d.AttemptID {
			t.Fatalf("backend attempt changed: %v", err)
		}
		if !errors.Is(BeforeTransfer(ctx), contract.ErrDispatchDenied) {
			t.Fatal("detached transfer")
		}
		d.AttemptID = ""
		store.skipPreflight = true
		reject(t, d, q)
		if store.outcome != "uncertain" {
			t.Fatal("missing final authorization check accepted")
		}
	})
	t.Run("probe is fixed and single use", func(t *testing.T) {
		d, store, _ := fixture(false)
		d.Purpose = "probe"
		if _, err := d.Approve(ctx, d.ConsentID, lease.JobID, grantID, q, digest(q)); err == nil {
			t.Fatal("probe carried evidence")
		}
		probe := contract.Request{Scope: s, Messages: []contract.Message{{Role: "user", Content: "Reply with exactly OK."}}, MaxOutputTokens: 128}
		c, err := d.Approve(ctx, d.ConsentID, lease.JobID, grantID, probe, digest(probe))
		if err != nil || !c.Strict {
			t.Fatalf("probe approval: %v", err)
		}
		if _, err = d.Send(ctx, lease, probe, emit); err != nil {
			t.Fatal(err)
		}
		reject(t, d, probe)
		if store.calls != 1 {
			t.Fatal("probe replay")
		}
	})
	t.Run("shared probe requires live admin rights", func(t *testing.T) {
		d, store, routes := fixture(false)
		d.Purpose = "probe"
		routes.row.Shared = true
		probe := contract.Request{Scope: s, Messages: []contract.Message{{Role: "user", Content: "Reply with exactly OK."}}, MaxOutputTokens: 128}
		if _, err := d.Approve(ctx, d.ConsentID, lease.JobID, grantID, probe, digest(probe)); !errors.Is(err, contract.ErrDispatchDenied) {
			t.Fatal("non-admin approved shared probe")
		}
		current := d.Authorize
		admin := true
		d.Authorize = func(ctx context.Context, q contract.Request) (*auth.User, time.Time, error) {
			user, expiry, err := current(ctx, q)
			if admin {
				user.Roles = []string{"admin"}
			}
			return user, expiry, err
		}
		if _, err := d.Approve(ctx, d.ConsentID, lease.JobID, grantID, probe, digest(probe)); err != nil {
			t.Fatal(err)
		}
		store.beforeWire = func() { admin = false }
		reject(t, d, probe)
		if store.calls != 0 || store.outcome != "denied" {
			t.Fatal("demoted actor sent shared probe")
		}
	})
	t.Run("preview timestamp is mandatory and bounded", func(t *testing.T) {
		d, store, _ := fixture(false)
		for _, stamp := range []time.Time{{}, now.Add(time.Hour), now.Add(-15 * time.Minute)} {
			d.PreviewedAt = stamp
			if _, err := d.Approve(ctx, d.ConsentID, lease.JobID, grantID, q, digest(q)); !errors.Is(err, contract.ErrConsentRequired) || store.consent.ID != "" {
				t.Fatalf("invalid preview %v: %v", stamp, err)
			}
		}
	})
	t.Run("join pending TLS authorization before settlement", func(t *testing.T) {
		d, store, _ := fixture(false)
		approve(t, d)
		started := make(chan struct{})
		finished := make(chan error, 1)
		store.beforeWire = func() {
			d.Authorize = func(ctx context.Context, _ contract.Request) (*auth.User, time.Time, error) {
				close(started)
				<-ctx.Done()
				return nil, time.Time{}, ctx.Err()
			}
		}
		store.asyncCheck = func(ctx context.Context) {
			go func() { finished <- BeforeTransfer(ctx) }()
			select {
			case <-started:
			case <-ctx.Done():
				t.Fatal("TLS authorization did not start")
			}
		}
		bounded, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		_, err := d.Send(bounded, lease, q, emit)
		if !errors.Is(err, context.Canceled) || store.outcome != "denied" || !store.usage.BytesKnown {
			t.Fatalf("TLS cancellation: %v, %s", err, store.outcome)
		}
		select {
		case e := <-finished:
			if !errors.Is(e, context.Canceled) {
				t.Fatal(e)
			}
		case <-bounded.Done():
			t.Fatal("TLS check failed to stop")
		}
	})
	t.Run("terminal emission rechecks live dispatch", func(t *testing.T) {
		for _, kind := range []string{"proposal", "finish", "usage"} {
			d, store, _ := fixture(false)
			req := q
			tool := &d.Service.Agents.Tools[0]
			tool.Collect = func(context.Context, contract.Scope, string) (Source, error) {
				t.Fatal("proposal executed")
				return Source{}, nil
			}
			req.Tools = []contract.ToolSchema{{Name: tool.ID, Schema: tool.InputSchema}}
			if _, err := d.Approve(ctx, d.ConsentID, lease.JobID, grantID, req, digest(req)); err != nil {
				t.Fatal(err)
			}
			store.stream = func(_ context.Context, emit func(contract.Delta) error) error {
				store.stopped.Store(true)
				delta := contract.Delta{Kind: kind}
				if kind == "proposal" {
					delta.Proposal = &contract.ToolProposal{Name: tool.ID}
				}
				return emit(delta)
			}
			delivered := false
			if _, err := d.Send(ctx, lease, req, func(contract.Delta) error { delivered = true; return nil }); err == nil || delivered {
				t.Fatalf("%s after stop", kind)
			}
		}
	})
	t.Run("monitor and expiry", func(t *testing.T) {
		d, store, _ := fixture(true)
		d.Purpose = "monitor"
		if _, err := d.Approve(ctx, d.ConsentID, lease.JobID, grantID, q, digest(q)); err == nil {
			t.Fatal("unattended approval")
		}
		d.Purpose = "investigation"
		approve(t, d)
		d.Purpose = "monitor"
		reject(t, d, q)
		d.Purpose = "investigation"
		store.consent.ExpiresAt = now.Add(-time.Second)
		reject(t, d, q)
		if store.calls != 0 {
			t.Fatal("monitor or expired transfer")
		}
	})
	t.Run("renewed lease and deadline bounds", func(t *testing.T) {
		d, store, _ := fixture(false)
		authorize := d.Authorize
		d.Authorize = func(ctx context.Context, q contract.Request) (*auth.User, time.Time, error) {
			user, _, err := authorize(ctx, q)
			return user, now.Add(time.Hour), err
		}
		d.PreviewedAt = now.Add(-7 * time.Minute)
		c, err := d.Approve(ctx, d.ConsentID, lease.JobID, grantID, q, digest(q))
		if err != nil || !c.ExpiresAt.Equal(now.Add(8*time.Minute)) {
			t.Fatalf("preview cap: %v, %v", c.ExpiresAt, err)
		}
		// A heartbeat extended the lease in the store, as reflected by a
		// successful CheckDispatch for the same epoch. The original timestamp
		// cannot cap an already renewed stream.
		first := lease
		first.ExpiresAt = time.Now().Add(10 * time.Second)
		store.stream = func(ctx context.Context, _ func(contract.Delta) error) error {
			end, ok := ctx.Deadline()
			if !ok || !end.After(first.ExpiresAt) || !end.After(now.Add(5*time.Minute)) || end.After(c.ExpiresAt) {
				return errors.New("bad deadline")
			}
			return nil
		}
		if _, err := d.Send(ctx, first, q, emit); err != nil {
			t.Fatalf("renewed lease: %v", err)
		}
	})
	t.Run("temporary authorization failure and bad schemas leave consent intact", func(t *testing.T) {
		d, _, _ := fixture(false)
		approve(t, d)
		authorize := d.Authorize
		d.Authorize = func(context.Context, contract.Request) (*auth.User, time.Time, error) {
			return nil, time.Time{}, errors.New("identity service offline")
		}
		if _, err := d.Send(ctx, lease, q, emit); !errors.Is(err, contract.ErrDispatchUnavailable) {
			t.Fatal(err)
		}
		d.Authorize = authorize
		bad := q
		bad.Tools = []contract.ToolSchema{{Name: "unknown"}}
		reject(t, d, bad)
		if _, err := d.Send(ctx, lease, q, emit); err != nil {
			t.Fatal("valid retry denied", err)
		}
	})
	t.Run("group loss at the wire invalidates consent after restoration", func(t *testing.T) {
		d, store, _ := fixture(false)
		approve(t, d)
		authorize := d.Authorize
		store.beforeWire = func() {
			d.Authorize = func(ctx context.Context, req contract.Request) (*auth.User, time.Time, error) {
				u, end, err := authorize(ctx, req)
				u.KubernetesGroups = nil
				return u, end, err
			}
		}
		reject(t, d, q)
		store.beforeWire, d.Authorize = nil, authorize
		reject(t, d, q)
		if store.calls != 0 || store.begins != 1 {
			t.Fatal("lost access did not permanently fence the approval")
		}
	})
	t.Run("agent disablement invalidates consent even during connection setup", func(t *testing.T) {
		for _, late := range []bool{false, true} {
			d, store, _ := fixture(false)
			approve(t, d)
			revoke := func() {
				agents := d.Service.Agents.Store.(*testAgentStore).agentRunStore
				agents[s.AgentID] = append(agents[s.AgentID], AgentRevision{ID: s.AgentID, Revision: 2, State: "disabled", DisableEpoch: 1})
			}
			if late {
				store.beforeWire = revoke
			} else {
				revoke()
			}
			reject(t, d, q)
			if store.calls != 0 || (!late && store.begins != 0) || (late && store.outcome != "denied") {
				t.Fatal("disabled agent transferred data")
			}
		}
	})
	t.Run("pinned scope and tool implementation required", func(t *testing.T) {
		d, store, _ := fixture(false)
		registry := d.Service.Agents
		a := &registry.Store.(*testAgentStore).agentRunStore[s.AgentID][0]
		for _, change := range []func(*contract.AgentConfig){
			func(c *contract.AgentConfig) { c.Model = "other" },
			func(c *contract.AgentConfig) { c.Profile = "extended" },
			func(c *contract.AgentConfig) { c.Groups = []string{"other"} },
			func(c *contract.AgentConfig) { c.Namespaces = []string{"other"} },
			func(c *contract.AgentConfig) { c.MaxBytes-- },
			func(c *contract.AgentConfig) { c.Tools = nil },
			func(c *contract.AgentConfig) { c.MaxSeconds = 1; d.PreviewedAt = now.Add(-time.Minute) },
		} {
			original := a.Config
			change(&a.Config)
			if _, err := d.Approve(ctx, d.ConsentID, lease.JobID, grantID, q, digest(q)); err == nil {
				t.Fatal("approved outside agent scope")
			}
			a.Config = original
			d.PreviewedAt = now
		}
		tool := &registry.Tools[0]
		req := q
		req.Tools = []contract.ToolSchema{{Name: tool.ID, Schema: tool.InputSchema}}
		if _, err := d.Approve(ctx, d.ConsentID, lease.JobID, grantID, req, digest(req)); err == nil {
			t.Fatal("unregistered tool")
		}
		tool.Collect = func(context.Context, contract.Scope, string) (Source, error) {
			t.Fatal("tool ran")
			return Source{}, nil
		}
		req.Tools[0].Schema = json.RawMessage(`{"type":"object"}`)
		if _, err := d.Approve(ctx, d.ConsentID, lease.JobID, grantID, req, digest(req)); err == nil {
			t.Fatal("schema substitution")
		}
		d.Service.Agents = nil
		if _, err := d.Approve(ctx, d.ConsentID, lease.JobID, grantID, q, digest(q)); err == nil || store.calls != 0 {
			t.Fatal("missing registry")
		}
	})
	t.Run("agent intersection precedes target reads", func(t *testing.T) {
		d, _, f := fixture(false)
		rule := &f.policy.Grants[0].Rules[0]
		rule.Fields = append(rule.Fields, "metadata")
		rule.Namespaces = append(rule.Namespaces, "other")
		rule.Targets = append(rule.Targets, "core/v1/pods/other/unknown/uid")
		user, _, _ := d.Authorize(ctx, q)
		got, err := d.Service.Eligible(ctx, user, s.ClusterID, grantID, "")
		if err != nil || !got.Allowed || len(got.Scope.Targets) != 1 || len(got.Scope.Namespaces) != 1 || len(got.Scope.Fields) != 2 {
			t.Fatal("broader route hid valid narrow agent", err)
		}
		expanded := q
		expanded.Scope.Fields = []string{"metadata"}
		if _, err := d.Approve(ctx, d.ConsentID, lease.JobID, grantID, expanded, digest(expanded)); err == nil {
			t.Fatal("explicit transfer expanded")
		}
	})
	t.Run("handoff cannot expand provider bytes", func(t *testing.T) {
		d, store, f := fixture(false)
		reg := d.Service.Agents
		rows := reg.Store.(*testAgentStore).agentRunStore
		user, _, _ := d.Authorize(ctx, q)
		original := s
		original.AgentPin = ""
		original.InvestigationID = uuid.NewString()
		var authorizedBytes int64
		check := func(_ context.Context, scope contract.Scope) (contract.Decision, error) {
			authorizedBytes = scope.MaxBytes
			scope.Groups = user.KubernetesGroups
			return contract.Decision{Scope: scope, Allowed: true, Level: 1}, nil
		}
		run, err := reg.Pin(ctx, original, check)
		if err != nil {
			t.Fatal(err)
		}
		next := original
		next.AgentID = uuid.NewString()
		next.MaxBytes = 64 << 10
		b := rows[s.AgentID][0]
		b.ID = next.AgentID
		b.Config.MaxBytes = next.MaxBytes
		rows[b.ID] = []AgentRevision{b}
		fresh, err := run.Handoff(ctx, user, next)
		if err != nil {
			t.Fatal(err)
		}
		f.policy.Grants[0].AgentID = next.AgentID
		d.Authorize = func(context.Context, contract.Request) (*auth.User, time.Time, error) {
			return user, now.Add(10 * time.Minute), nil
		}
		req := q
		req.Scope = fresh.Scope()
		d.Maximum.Bytes = original.MaxBytes + 1
		if _, err = d.Approve(ctx, d.ConsentID, lease.JobID, grantID, req, digest(req)); !errors.Is(err, contract.ErrInvalidUsage) {
			t.Fatal("handoff expanded provider bytes", err)
		}
		if authorizedBytes != original.MaxBytes || req.Scope.MaxBytes != original.MaxBytes {
			t.Fatal("oversized scope authorized")
		}
		d.Maximum.Bytes = original.MaxBytes
		if _, err = d.Approve(ctx, d.ConsentID, lease.JobID, grantID, req, digest(req)); err != nil {
			t.Fatal(err)
		}
		if _, err = d.Send(ctx, lease, req, emit); err != nil || store.calls != 1 {
			t.Fatal("valid narrowed transfer denied", err)
		}
	})
	t.Run("A to B to A invalidates prior consent and stops old streams", func(t *testing.T) {
		for _, phase := range []string{"approval", "send", "tls", "stream"} {
			d, store, _ := fixture(false)
			reg := d.Service.Agents
			rows := reg.Store.(*testAgentStore).agentRunStore
			u, _, _ := d.Authorize(ctx, q)
			check := func(_ context.Context, s contract.Scope) (contract.Decision, error) {
				s.Groups = u.KubernetesGroups
				return contract.Decision{Scope: s, Allowed: true, Level: 1}, nil
			}
			original := s
			original.AgentPin = ""
			original.InvestigationID = uuid.NewString()
			run, err := reg.Pin(ctx, original, check)
			if err != nil {
				t.Fatal(err)
			}
			req := q
			req.Scope = run.Scope()
			next := original
			next.AgentID = uuid.NewString()
			b := rows[s.AgentID][0]
			b.ID = next.AgentID
			rows[b.ID] = []AgentRevision{b}
			handoff := func() {
				active, err := run.Handoff(ctx, u, next)
				if err != nil {
					t.Fatal(err)
				}
				if _, err = active.Handoff(ctx, u, original); err != nil {
					t.Fatal(err)
				}
			}
			if phase == "approval" {
				handoff()
				if _, err = d.Approve(ctx, d.ConsentID, lease.JobID, grantID, req, digest(req)); err == nil {
					t.Fatal("approved stale pin")
				}
				continue
			}
			if _, err = d.Approve(ctx, d.ConsentID, lease.JobID, grantID, req, digest(req)); err != nil {
				t.Fatal(err)
			}
			switch phase {
			case "send":
				handoff()
			case "tls":
				store.beforeWire = handoff
			case "stream":
				store.stream = func(_ context.Context, emit func(contract.Delta) error) error {
					handoff()
					return emit(contract.Delta{Kind: "text"})
				}
			}
			delivered := false
			if _, err = d.Send(ctx, lease, req, func(contract.Delta) error { delivered = true; return nil }); err == nil || delivered || phase != "stream" && store.calls > 0 {
				t.Fatal("old consent reused", phase)
			}
		}
	})
	t.Run("changed encoding before network", func(t *testing.T) {
		d, store, _ := fixture(false)
		approve(t, d)
		store.beforeWire = func() {
			d.Prepare = func(Route, contract.Decision, contract.Request, contract.Usage) (PreparedTransfer, error) {
				return recordingTransfer{store, digest(changed)}, nil
			}
		}
		if _, err := d.Send(ctx, lease, q, emit); !errors.Is(err, contract.ErrConsentRequired) || store.calls != 0 || store.outcome != "denied" {
			t.Fatalf("changed request: %v, %s", err, store.outcome)
		}
	})
	t.Run("mismatch before approval", func(t *testing.T) {
		d, store, _ := fixture(false)
		if _, err := d.Approve(ctx, d.ConsentID, lease.JobID, grantID, q, digest(changed)); err == nil || store.consent.ID != "" {
			t.Fatal("saved wrong digest")
		}
		approve(t, d)
		reject(t, d, changed)
		if store.calls != 0 {
			t.Fatal("changed first request")
		}
	})
	t.Run("revocation after reservation or during connection setup", func(t *testing.T) {
		for _, late := range []bool{false, true} {
			d, store, _ := fixture(false)
			approve(t, d)
			revoke := func() { d.Authorize = nil }
			if late {
				store.beforeWire = revoke
			} else {
				store.afterBegin = revoke
			}
			reject(t, d, q)
			if store.calls != 0 || store.outcome != "denied" || !store.usage.BytesKnown || store.usage.Bytes != 0 {
				t.Fatalf("preflight %v: %s, %v", late, store.outcome, store.usage)
			}
		}
	})
	t.Run("proposal cannot authorize a write", func(t *testing.T) {
		d, store, _ := fixture(false)
		approve(t, d)
		store.stream = func(_ context.Context, emit func(contract.Delta) error) error {
			return emit(contract.Delta{Kind: "proposal", Proposal: &contract.ToolProposal{Name: "delete"}})
		}
		delivered := false
		if _, err := d.Send(ctx, lease, q, func(contract.Delta) error { delivered = true; return nil }); err == nil || delivered || store.calls != 1 {
			t.Fatal("unapproved proposal forwarded")
		}
	})
	t.Run("stop cancels active stream and prevents reuse", func(t *testing.T) {
		d, store, _ := fixture(false)
		approve(t, d)
		started := make(chan struct{})
		store.stream = func(ctx context.Context, _ func(contract.Delta) error) error {
			close(started)
			<-ctx.Done()
			return ctx.Err()
		}
		done := make(chan error, 1)
		bounded, cancel := context.WithTimeout(ctx, 4*time.Second)
		defer cancel()
		go func() { _, err := d.Send(bounded, lease, q, emit); done <- err }()
		select {
		case <-started:
		case <-bounded.Done():
			t.Fatal("stream never started")
		}
		if err := d.Stop(ctx, s.ActorID, s.SessionID, s.ClusterID, s.InvestigationID, "bad"); err == nil || store.stopped.Load() {
			t.Fatal("malformed stop operation accepted")
		}
		op := uuid.NewString()
		if err := d.Stop(ctx, s.ActorID, s.SessionID, s.ClusterID, s.InvestigationID, op); err != nil || store.stopID != op {
			t.Fatal(err)
		}
		select {
		case err := <-done:
			if err == nil || store.outcome != "uncertain" {
				t.Fatal("stopped request succeeded")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("stream never stopped")
		}
		reject(t, d, q)
		if store.calls != 1 {
			t.Fatal("reused stopped approval")
		}
	})
}
