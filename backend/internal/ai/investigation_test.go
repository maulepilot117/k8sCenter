package ai_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/ai/provider"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/store"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic/fake"
)

type rejectingQueue struct{ *store.AIStore }

type budgetFailureStore struct {
	*store.AIStore
	afterSend bool
	onSettled func(string)
}

func (s budgetFailureStore) BeginDispatch(ctx context.Context, l contract.Lease, a contract.DispatchAttempt) error {
	if s.afterSend {
		return s.AIStore.BeginDispatch(ctx, l, a)
	}
	return contract.ErrBudgetExceeded
}

func (s budgetFailureStore) EndDispatch(ctx context.Context, l contract.Lease, a contract.DispatchAttempt, u contract.Usage, outcome string) error {
	if err := s.AIStore.EndDispatch(ctx, l, a, u, outcome); err != nil {
		return err
	}
	if s.onSettled != nil {
		s.onSettled(l.JobID)
		return nil
	}
	return contract.ErrBudgetExceeded
}

func (rejectingQueue) AdmitHandoff(context.Context, contract.Job, *contract.Thread, string, int64, string, int) error {
	return contract.ErrQueueFull
}

func TestAIInvestigationLifecycle(t *testing.T) {
	ctx := t.Context()
	db := transferDatabase(t)
	s := store.NewAIStore(db, "local", strings.Repeat("k", 32))
	must := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	u := &auth.User{ID: uuid.NewString(), SessionID: uuid.NewString(), KubernetesUsername: "alice"}
	must(store.NewClusterStore(db.Pool, "").EnsureLocal(ctx, "local", "in-cluster"))
	c, err := s.SaveConnection(ctx, "admin", contract.Connection{Shared: true, Kind: "litellm", Endpoint: "https://gateway.example"}, []byte("fixture"))
	must(err)
	p, err := s.Policies(ctx, "local")
	must(err)
	now := time.Now().UTC().Truncate(time.Microsecond)
	const target = "apps/v1/deployments/dev/web/id"
	rule := contract.Policy{Effect: "allow", ActorIDs: []string{u.ID}, Profile: "balanced", Namespaces: []string{"dev"}, Targets: []string{target}, Fields: []string{"prompt", "instructions", "output", "status", "graph"}, Tools: []string{"deployment-status", "dependency-graph"}, ExpiresAt: now.Add(time.Hour)}
	rule.MaxLevel = new(3) // The built-in agents still cap this run at level one.
	grant := contract.ExportGrant{ID: uuid.NewString(), RouteID: c.ID, RouteRev: c.Revision, Rules: []contract.Policy{rule}}
	for _, agent := range []string{"sre", "general"} {
		grant.Assignments = append(grant.Assignments, contract.Assignment{ID: uuid.NewString(), AgentID: agent, AgentRev: 1, Model: "review", Rules: []contract.Policy{rule}})
	}
	p.Grants = []contract.ExportGrant{grant}
	must(s.PutPolicies(ctx, "admin", p))
	must(s.CreateBudget(ctx, contract.Budget{ID: uuid.NewString(), ActorID: u.ID, StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour), Calls: 10, Bytes: 8 << 20, Tokens: 100000}))
	obj := new(unstructured.Unstructured)
	const deployment = `{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"namespace":"dev","name":"web","uid":"id"},"status":{"readyReplicas":2}}`
	must(obj.UnmarshalJSON([]byte(deployment)))
	dyn := fake.NewSimpleDynamicClient(runtime.NewScheme(), obj)
	reg := &ai.Registry{Store: s, Tools: ai.NativeTools()}
	reads := 0
	rec := &transferRecorder{}
	reg.Tools[0].Collect = func(_ context.Context, q contract.Scope, target string) (ai.Source, error) {
		reads++
		return ai.Source{Scope: q, Target: target, Kind: "object", Verb: "get", ObservedAt: time.Now(), Complete: true, Raw: []byte(deployment)}, nil
	}
	svc := &ai.Service{Store: s, Agents: reg, Clients: transferCluster{dyn: dyn}, Router: &ai.Router{Store: s, Policies: s, Destinations: &ai.DestinationPolicy{}}}
	i := ai.NewInvestigations(svc, s)
	i.Session = func(_ context.Context, id, sid string) (*auth.User, time.Time, error) {
		if id != u.ID || sid != u.SessionID {
			return nil, time.Time{}, contract.ErrDispatchDenied
		}
		return u, now.Add(time.Hour), nil
	}
	i.Prepare = func(route ai.Route, d contract.Decision, q contract.Request, max contract.Usage, m ai.Model) (ai.PreparedTransfer, error) {
		return provider.PrepareTransfer(provider.Dependencies{GatewayBinder: rec, Gateway: ai.GatewayPolicy{Kind: c.Kind, RouteID: c.ID, Revision: c.Revision, Endpoint: c.Endpoint, Model: m.ID, Tenant: "ops", Auth: "virtual", CredentialSHA256: sha256.Sum256([]byte("synthetic"))}, Model: m, Maximum: max, Timeout: 5 * time.Second, Route: route, Decision: d}, q, "investigation")
	}
	i.Model = func(context.Context, string, int64, string) (contract.ModelSnapshot, error) {
		return contract.ModelSnapshot{RouteID: c.ID, RouteRev: c.Revision, Model: "review", ContextLimit: new(int64(4096)), Streaming: new(true), Tools: new(true)}, nil
	}
	checkDetail := func(v ai.InvestigationView, follow, consent bool) {
		t.Helper()
		b, err := json.Marshal(v)
		must(err)
		var detail struct {
			Scope       map[string]any
			Level       int
			CanFollowUp *bool
		}
		must(json.Unmarshal(b, &detail))
		if detail.Level != 1 || detail.CanFollowUp == nil || *detail.CanFollowUp != follow {
			t.Fatalf("incorrect level or follow-up eligibility in %s", v.State)
		}
		if (v.Preview != nil) != consent || (v.Digest != "") != consent || (!consent && v.Strict) {
			t.Fatal("incorrect consent disclosure")
		}
		fields := []string{"clusterId", "generation", "routeId", "routeRev", "model", "profile", "namespaces", "targets", "tools", "fields", "since", "until", "expiresAt", "maxBytes"}
		for key := range detail.Scope {
			if !slices.Contains(fields, key) {
				t.Fatalf("internal scope key %q exposed", key)
			}
		}
		q := detail.Scope
		targets, _ := q["targets"].([]any)
		if len(q) != len(fields) || q["clusterId"] != "local" || q["routeId"] != c.ID || q["model"] != "review" ||
			q["profile"] != "balanced" || q["tools"] == nil || len(targets) != 1 || targets[0] != target {
			t.Fatal("missing pinned display scope")
		}
	}
	claim := func() contract.Lease { t.Helper(); l, e := s.Claim(ctx, uuid.NewString(), "shared"); must(e); return l }
	checkRunning := func(id, phase string) {
		t.Helper()
		v, e := i.Detail(ctx, u, "local", id)
		must(e)
		if v.State != "running" || v.Preview != nil || v.Digest != "" || v.Strict || v.CanFollowUp == nil || *v.CanFollowUp {
			t.Errorf("reopened %s as %s, preview=%t", phase, v.State, v.Preview != nil)
		}
	}
	start := func(temp bool) (string, string) {
		id, e := i.Start(ctx, u, "local", ai.InvestigationInput{GrantID: grant.ID, AssignmentID: grant.Assignments[0].ID, Message: "Private fact about the web deployment", Temporary: temp, Tool: "deployment-status", Target: target})
		must(e)
		l := claim()
		event := contract.Event{JobID: l.JobID, Kind: "collect", Sequence: 1}
		must(i.Advance(ctx, l, event))
		before := reads
		if i.Advance(ctx, l, event) == nil || reads != before || reads == 0 {
			t.Fatal("stale event replayed or no collection")
		}
		checkRunning(id, "before consent parks")
		other := *u
		other.SessionID += "-other"
		if i.Progress(&other, "local", id) != nil || i.Progress(u, "other", id) != nil {
			t.Fatal("progress leaked across session or cluster")
		}
		progress := i.Progress(u, "local", id)
		if a, e := i.Next(ctx, l); e != nil || a != "parked" {
			t.Fatal(a, e)
		}
		select {
		case <-progress:
		default:
			t.Fatal("park failed to wake answer stream")
		}
		return id, l.JobID
	}
	approve := func(id string) {
		v, e := i.Detail(ctx, u, "local", id)
		must(e)
		if v.State != "awaiting_consent" || len(v.Evidence) == 0 {
			t.Fatalf("missing preview %s", v.State)
		}
		preview, e := i.Preview(ctx, u, "local", v.JobID)
		must(e)
		raw, e := hex.DecodeString(v.Digest)
		must(e)
		_, e = i.Approve(ctx, u, preview, uuid.NewString(), [32]byte(raw))
		must(e)
	}
	t.Run("contextual entry", func(t *testing.T) {
		must := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		in := ai.InvestigationInput{GrantID: grant.ID, AssignmentID: grant.Assignments[0].ID, Message: "Investigate rollout", Temporary: true, Tool: "dependency-graph", Target: target}
		in.Intent, in.Generation = "investigate", "replaced"
		before := len(dyn.Actions())
		if _, err := i.Start(ctx, u, "local", in); !errors.Is(err, contract.ErrDispatchDenied) {
			t.Fatal("stale registration admitted", err)
		}
		if len(dyn.Actions()) != before {
			t.Fatal("stale registration triggered Kubernetes reads")
		}
		index := slices.IndexFunc(reg.Tools, func(tool ai.Tool) bool { return tool.ID == in.Tool })
		reg.Tools[index].Collect = func(_ context.Context, q contract.Scope, pin string) (ai.Source, error) {
			if pin != target || !slices.Equal(q.Tools, []string{in.Tool, "deployment-status"}) || !slices.Contains(q.Fields, "status") {
				t.Error("wrong rollout scope")
			}
			return ai.Source{Scope: q, Target: pin, Kind: "graph", Verb: "get", ObservedAt: time.Now(), Complete: false, Raw: []byte(`{"target":"apps/v1/deployments/dev/web/id","nodeCount":1,"edgeCount":0}`)}, nil
		}
		defer func() { reg.Tools[index].Collect = nil }()
		in.Generation = p.Generation
		beforeStatus := reads
		id, err := i.Start(ctx, u, "local", in)
		must(err)
		if action, err := i.Next(ctx, claim()); err != nil || action != "parked" {
			t.Fatal("context did not park for preview", action, err)
		}
		v, err := i.Detail(ctx, u, "local", id)
		must(err)
		if v.Intent != "investigate" || v.Target != target || v.State != "awaiting_consent" || v.Preview == nil || len(v.Evidence) != 2 || !v.Evidence[0].Incomplete || rec.calls != 0 {
			t.Fatalf("missing partial graph or consent, state %q", v.State)
		}
		if reads != beforeStatus+1 || v.Evidence[1].Kind != "object" || v.Evidence[1].Target != target || !strings.Contains(v.Evidence[1].Text, `"readyReplicas":2`) {
			t.Fatal("expected one independently projected rollout status")
		}
		for _, observation := range v.Evidence {
			if !slices.Contains(v.Preview.EvidenceIDs, observation.ID) || !slices.ContainsFunc(v.Preview.Messages, func(m contract.Message) bool { return strings.Contains(m.Content, observation.ID) }) {
				t.Error("observation missing from consent preview", observation.Kind)
			}
		}
		must(i.Change(ctx, u, "local", id, ai.InvestigationInput{GrantID: grant.ID, AssignmentID: grant.Assignments[1].ID, Message: "New question"}, true))
		v, err = i.Detail(ctx, u, "local", id)
		must(err)
		if v.Intent != "" || v.Target != "" {
			t.Fatal("handoff inherited prior context")
		}
		must(i.Stop(ctx, u, "local", id, uuid.NewString()))
		original := reg.Tools[0].Collect
		defer func() { reg.Tools[0].Collect = original }()
		reg.Tools[0].Collect = func(ctx context.Context, q contract.Scope, pin string) (ai.Source, error) {
			src, err := original(ctx, q, pin)
			src.Raw = []byte(strings.Replace(deployment, `"readyReplicas":2`, `"conditions":[{"message":"private-condition"}]`, 1))
			return src, err
		}
		id, err = i.Start(ctx, u, "local", in)
		must(err)
		if action, err := i.Next(ctx, claim()); err != nil || action != "parked" {
			t.Fatal("missing manual review", action, err)
		}
		v, err = i.Detail(ctx, u, "local", id)
		must(err)
		if v.State != "awaiting_consent" || v.Preview == nil || len(v.Evidence) != 2 || v.Evidence[0].Kind != "graph" ||
			!v.Evidence[1].Incomplete || !strings.Contains(v.Evidence[1].Text, "unavailable") || rec.calls != 0 {
			t.Fatal("lost graph or missing status warning", v.State)
		}
		must(i.Stop(ctx, u, "local", id, uuid.NewString()))
	})
	id, jobID := start(false)
	retainedID := id
	normalModel := i.Model
	i.Model = func(ctx context.Context, route string, rev int64, name string) (contract.ModelSnapshot, error) {
		m, err := normalModel(ctx, route, rev, name)
		m.Streaming = new(false)
		return m, err
	}
	view, err := i.Detail(ctx, u, "local", id)
	must(err)
	checkDetail(view, false, true)
	other := *u
	other.SessionID = uuid.NewString()
	otherSession := func(context.Context, string, string) (*auth.User, time.Time, error) {
		return &other, now.Add(time.Hour), nil
	}
	original := i.Session
	i.Session = otherSession
	redacted, err := i.Detail(ctx, &other, "local", id)
	must(err)
	checkDetail(redacted, false, false)
	i.Session = original
	raw, err := hex.DecodeString(view.Digest)
	must(err)
	held, err := i.Preview(ctx, u, "local", jobID)
	must(err)
	if _, e := i.Approve(ctx, u, held, uuid.NewString(), [32]byte(raw)); e == nil {
		t.Error("stale model capabilities accepted")
	}
	i.Model = normalModel
	must(i.Stop(ctx, u, "local", id, uuid.NewString()))
	id, _ = start(false)
	approve(id)
	l := claim()
	must(i.Stop(ctx, u, "local", id, uuid.NewString()))
	if i.Dispatch(ctx, l) == nil || rec.calls != 0 {
		t.Fatal("late send")
	}
	id, previous := start(false)
	prior, err := i.Detail(ctx, u, "local", id)
	must(err)
	checkDetail(prior, false, true)
	beforeHandoff, _, err := i.NextEvent(ctx, u, "local", id, 0, "")
	must(err)
	citation, _, err := i.NextEvent(ctx, u, "local", id, 2, beforeHandoff.Cursor)
	must(err)
	if citation.Kind != "citation" || len(citation.EvidenceIDs) != 1 {
		t.Fatal("missing observation reference", citation)
	}
	must(i.Change(ctx, u, "local", id, ai.InvestigationInput{GrantID: grant.ID, AssignmentID: grant.Assignments[1].ID, Message: "Review the new request"}, true))
	var oldStatus string
	must(db.Pool.QueryRow(ctx, "SELECT status FROM ai_jobs WHERE id=$1", previous).Scan(&oldStatus))
	if oldStatus == "waiting" {
		t.Error("handoff retained old queue slot")
	}
	l = claim()
	_, err = i.Next(ctx, l)
	must(err)
	preview, err := i.Preview(ctx, u, "local", l.JobID)
	must(err)
	b, _ := json.Marshal(preview.Request)
	if strings.Contains(string(b), "Private fact") || strings.Contains(string(b), "readyReplicas") {
		t.Fatal("inherited private facts")
	}
	v, err := i.Detail(ctx, u, "local", id)
	must(err)
	digest, err := hex.DecodeString(v.Digest)
	must(err)
	_, err = i.Approve(ctx, u, preview, uuid.NewString(), [32]byte(digest))
	must(err)
	checkRunning(id, "after approval before dispatch")
	l = claim()
	must(i.Dispatch(ctx, l))
	checkRunning(id, "before completion parks")
	if a, e := i.Next(ctx, l); e != nil || a != "parked" {
		t.Fatal(a, e)
	}
	if rec.calls != 1 || strings.Contains(string(rec.body), "Private fact") {
		t.Fatal("missing authorized send")
	}
	v, err = i.Detail(ctx, u, "local", id)
	must(err)
	if v.State != "complete" {
		t.Fatal(v.State)
	}
	checkDetail(v, true, false)
	i.Session = otherSession
	redacted, err = i.Detail(ctx, &other, "local", id)
	must(err)
	checkDetail(redacted, false, false)
	i.Session = original
	snapshot := ai.NewInvestigations(svc, s)
	snapshot.Session = i.Session
	retained, err := snapshot.Detail(ctx, u, "local", id)
	must(err)
	checkDetail(retained, false, false)
	if retained.AgentID != "general" || len(retained.Scope.Tools) != 0 || retained.Scope.ExpiresAt.After(prior.Scope.ExpiresAt) {
		t.Fatal("handoff did not retain the new agent's tools and bounded deadline")
	}
	if _, _, err = i.NextEvent(ctx, u, "local", id, 1, beforeHandoff.Cursor); !errors.Is(err, contract.ErrCursorExpired) {
		t.Fatal("reused handoff cursor", err)
	}
	var seq int64
	var cursor, answer string
	for range 32 {
		e, done, err := i.NextEvent(ctx, u, "local", id, seq, cursor)
		must(err)
		if done {
			break
		}
		if e.JobID != l.JobID || e.Sequence != seq+1 || e.Kind == "citation" {
			t.Fatal("invalid handoff stream", e)
		}
		if e.Kind == "delta" {
			answer += e.Payload.Text
		}
		cursor, seq = e.Cursor, e.Sequence
	}
	if answer == "" || answer != v.Messages[len(v.Messages)-1].Content || rec.calls != 1 {
		t.Fatal("replayed inference or unscreened answer")
	}
	session := i.Session
	refreshes := 0
	i.Session = func(context.Context, string, string) (*auth.User, time.Time, error) {
		fresh := *u
		refreshes++
		if refreshes == 1 {
			fresh.KubernetesGroups = []string{"revoked"}
		}
		return &fresh, now.Add(time.Hour), nil
	}
	if _, e := i.Detail(ctx, u, "local", id); e == nil {
		t.Error("accepted changed membership during read")
	}
	i.Session = session
	// A second tab can finish a handoff while the first still shows the old
	// destination. Neither a stale nor an absent job ID may reuse its consent.
	for _, job := range []string{previous, ""} {
		if e := i.Change(ctx, u, "local", id, ai.InvestigationInput{JobID: job, Message: "For the previous destination"}, false); !errors.Is(e, contract.ErrConflict) {
			t.Fatal("follow-up without the current job did not conflict", e)
		}
	}
	must(i.Change(ctx, u, "local", id, ai.InvestigationInput{JobID: v.JobID, Message: "Is the deployment ready?"}, false))
	l = claim()
	if a, e := i.Next(ctx, l); e != nil || a != "investigate" {
		t.Fatal("default consent follow-up", a, e)
	}
	checkRunning(id, "follow-up with existing consent")
	rec.truncated = true
	must(i.Dispatch(ctx, l))
	rec.truncated = false
	if a, e := i.Next(ctx, l); e != nil || a != "parked" {
		t.Fatal(a, e)
	}
	v, err = i.Detail(ctx, u, "local", id)
	must(err)
	if v.State != "denied" || v.Reason != "output_limit" || v.DiagnosticCode != "output_limit" || uuid.Validate(v.RequestID) != nil || v.OutputTokenLimit != 1024 || v.Messages[len(v.Messages)-1].Role == "assistant" {
		t.Error("truncated output was treated as a complete answer")
	}
	for range 32 {
		e, done, err := i.NextEvent(ctx, u, "local", id, seq, cursor)
		must(err)
		if done {
			break
		}
		if e.Kind == "delta" || e.Sequence != seq+1 {
			t.Fatal("truncated answer released", e)
		}
		seq = e.Sequence
	}
	if _, err = i.Detail(ctx, &auth.User{ID: uuid.NewString(), SessionID: u.SessionID}, "local", id); !errors.Is(err, contract.ErrNoJob) {
		t.Fatal("foreign read")
	}
	paused, err := i.Start(ctx, u, "local", ai.InvestigationInput{GrantID: grant.ID, AssignmentID: grant.Assignments[0].ID, Message: "Please check", Temporary: true})
	must(err)
	l = claim()
	i.Session = func(context.Context, string, string) (*auth.User, time.Time, error) {
		return nil, time.Time{}, contract.ErrDispatchUnavailable
	}
	if a, e := i.Next(ctx, l); e != nil || a != "parked" {
		t.Fatal("could not pause", a, e)
	}
	i.Session = session
	pausedView, err := i.Detail(ctx, u, "local", paused)
	must(err)
	checkDetail(pausedView, true, false)
	if e := i.Change(ctx, u, "local", paused, ai.InvestigationInput{JobID: previous, Resume: true}, false); !errors.Is(e, contract.ErrConflict) {
		t.Fatal("resume with stale job did not conflict", e)
	}
	must(i.Change(ctx, u, "local", paused, ai.InvestigationInput{JobID: pausedView.JobID, Resume: true}, false))
	l = claim()
	if a, e := i.Next(ctx, l); e != nil || a != "parked" {
		t.Fatal(a, e)
	}
	if v, e := i.Detail(ctx, u, "local", paused); e != nil || v.State != "awaiting_consent" {
		t.Fatal("resume failed", e)
	}
	i.SignOut(ctx, u.ID, u.SessionID)
	if i.TemporaryBytes() != 0 {
		t.Fatal("signout retained temporary bytes")
	}
	id2, _ := start(true)
	approve(id2)
	lease2 := claim()
	i.Session = func(context.Context, string, string) (*auth.User, time.Time, error) {
		return nil, time.Time{}, contract.ErrDispatchUnavailable
	}
	must(i.Dispatch(ctx, lease2))
	i.Session = session
	checkRunning(id2, "before pause parks")
	if a, e := i.Next(ctx, lease2); e != nil || a != "parked" {
		t.Fatal(a, e)
	}
	if v, e := i.Detail(ctx, u, "local", id2); e != nil || v.State != "paused" {
		t.Errorf("directory disruption before send: %s %v", v.State, e)
	}
	must(i.Stop(ctx, u, "local", id2, uuid.NewString()))
	normal := i
	for _, tc := range []struct {
		afterSend bool
		wantState string
		wantCalls int
	}{{false, "denied", 0}, {true, "uncertain", 1}} {
		i = ai.NewInvestigations(svc, budgetFailureStore{AIStore: s, afterSend: tc.afterSend})
		i.Model, i.Session, i.Prepare = normal.Model, normal.Session, normal.Prepare
		run, _ := start(false)
		approve(run)
		lease := claim()
		before := rec.calls
		must(i.Dispatch(ctx, lease))
		_, err := i.Next(ctx, lease)
		must(err)
		v, err := i.Detail(ctx, u, "local", run)
		must(err)
		if v.State != tc.wantState || v.Preview != nil || rec.calls-before != tc.wantCalls {
			t.Errorf("budget failure afterSend=%t: state=%s calls=%d", tc.afterSend, v.State, rec.calls-before)
		}
	}
	i = normal
	// A terminal transport failure still needs to reach a late temporary
	// subscriber, but cannot be resumed, persisted or read after sign-out.
	temporary, _ := start(true)
	approve(temporary)
	failed := claim()
	rec.redirect = true
	must(i.Dispatch(ctx, failed))
	rec.redirect = false
	beforePark, err := i.Detail(ctx, u, "local", temporary)
	must(err)
	if action, err := i.Next(ctx, failed); err != nil || action != "parked" {
		t.Fatal("failed transfer did not park", action, err)
	}
	late, err := i.Detail(ctx, u, "local", temporary)
	must(err)
	if late.State != "uncertain" || late.DiagnosticCode != "delivery_uncertain" || uuid.Validate(late.RequestID) != nil || late.RequestID != beforePark.RequestID {
		t.Fatal("missing temporary delivery warning", late.State, late.DiagnosticCode)
	}
	checkDetail(late, false, false)
	if err := i.Change(ctx, u, "local", temporary, ai.InvestigationInput{JobID: failed.JobID, Resume: true}, false); !errors.Is(err, contract.ErrConflict) {
		t.Fatal("resumed a terminal dispatch", err)
	}
	if _, err := s.LoadThread(ctx, u.ID, "local", temporary); !errors.Is(err, contract.ErrNoJob) {
		t.Fatal("temporary failure persisted", err)
	}
	i.SignOut(ctx, u.ID, u.SessionID)
	if _, err := i.Detail(ctx, u, "local", temporary); !errors.Is(err, contract.ErrNoJob) || i.TemporaryBytes() != 0 {
		t.Fatal("temporary warning survived sign-out", err)
	}
	// Preserve the last committed snapshot when a worker cannot retain new
	// evidence or an already paid answer. No worker may send the job again.
	for _, paid := range []bool{false, true} {
		beforeCalls, beforeReads := rec.calls, reads
		var run string
		if paid {
			run, _ = start(false)
			approve(run)
		} else {
			run, err = i.Start(ctx, u, "local", ai.InvestigationInput{GrantID: grant.ID, AssignmentID: grant.Assignments[0].ID, Message: "Check status", Tool: "deployment-status", Target: target})
			must(err)
		}
		lease := claim()
		used, limit, err := s.AIContentUsage(ctx)
		must(err)
		// Enough for the collecting/running state change alone.
		must(s.ConfigureAIContentQuota(ctx, used+96))
		if paid {
			err = i.Dispatch(ctx, lease)
		} else {
			_, err = i.Next(ctx, lease)
		}
		must(s.ConfigureAIContentQuota(ctx, limit))
		if !errors.Is(err, contract.ErrLeaseLost) || reads <= beforeReads {
			t.Fatalf("quota did not fence worker after collection (paid=%t): %v", paid, err)
		}
		if err := i.Dispatch(ctx, lease); err == nil {
			t.Fatal("quota allowed replay")
		}
		want := 0
		if paid {
			want = 1
		}
		var completed int
		must(db.Pool.QueryRow(ctx, `SELECT count(*) FROM ai_dispatches d JOIN ai_consents c ON c.id=d.consent_id
			JOIN ai_reservations r USING(attempt_id) WHERE c.job_id=$1 AND d.outcome='success' AND r.settled_at IS NOT NULL`, lease.JobID).Scan(&completed))
		if rec.calls-beforeCalls != want || completed != want {
			t.Fatalf("calls %d settled %d want %d", rec.calls-beforeCalls, completed, want)
		}
		v, err := i.Detail(ctx, u, "local", run)
		must(err)
		if v.State != "quota" || v.Preview != nil || *v.CanFollowUp || len(v.Messages) != 1 {
			t.Fatalf("quota verdict %s", v.State)
		}
		var status string
		must(db.Pool.QueryRow(ctx, "SELECT status FROM ai_jobs WHERE id=$1", lease.JobID).Scan(&status))
		if status != "failed" {
			t.Fatal(status)
		}
	}
	for _, change := range []string{"groups", "username", "epoch"} {
		run, err := i.Start(ctx, u, "local", ai.InvestigationInput{GrantID: grant.ID, AssignmentID: grant.Assignments[0].ID, Message: "Check status", Tool: "deployment-status", Target: target})
		must(err)
		lease := claim()
		before := reads
		i.Session = func(ctx context.Context, _, _ string) (*auth.User, time.Time, error) {
			fresh := *u
			fresh.KubernetesGroups = []string{"log-readers"}
			// Membership changes after collection has captured its user.
			if _, ok := auth.UserFromContext(ctx); ok {
				switch change {
				case "groups":
					fresh.KubernetesGroups = nil
				case "username":
					fresh.KubernetesUsername = "changed"
				case "epoch":
					fresh.SessionEpoch++
				}
			}
			return &fresh, now.Add(time.Hour), nil
		}
		_, err = i.Next(ctx, lease)
		must(err)
		i.Session = session
		v, err := i.Detail(ctx, u, "local", run)
		must(err)
		if reads != before || v.State != "denied" {
			t.Errorf("changed %s before tool: reads=%d state=%s", change, reads-before, v.State)
		}
	}
	i = ai.NewInvestigations(svc, rejectingQueue{s})
	i.Model, i.Session, i.Prepare = normal.Model, normal.Session, normal.Prepare
	temp, _ := start(true)
	if e := i.Change(ctx, u, "local", temp, ai.InvestigationInput{GrantID: grant.ID, AssignmentID: grant.Assignments[1].ID, Message: "new question"}, true); !errors.Is(e, contract.ErrQueueFull) {
		t.Error("missed queue rejection", e)
	}
	if v, e := i.Detail(ctx, u, "local", temp); e != nil || v.AgentID != "sre" || v.Digest == "" {
		t.Fatal("failed handoff lost original run", e)
	}
	approve(temp)
	i.Sweep(ctx, now.Add(2*time.Hour))
	if i.TemporaryBytes() != 0 {
		t.Fatal("retained temporary bytes")
	}
	if _, err = i.Detail(ctx, u, "local", temp); err == nil {
		t.Fatal("temporary content survived expiry")
	}
	if _, err = s.LoadThread(ctx, u.ID, "local", temp); err == nil {
		t.Fatal("temporary thread reached storage")
	}
	restarted := ai.NewInvestigations(svc, s)
	restarted.Session = i.Session
	if _, done, err := restarted.NextEvent(ctx, u, "local", id, seq, cursor); err != nil || !done {
		t.Fatal("lost persisted cursor", err)
	}
	found, err := restarted.History(ctx, u, "local", "new request")
	must(err)
	if len(found) != 1 || found[0].ID != id {
		t.Fatal("encrypted history missing after restart")
	}
	list, err := json.Marshal(found)
	must(err)
	for _, key := range []string{"scope", "level", "canFollowUp", "preview", "digest"} {
		if strings.Contains(string(list), `"`+key+`":`) {
			t.Errorf("history list exposed detail field %s", key)
		}
	}
	// A new session for the same LDAP DN can have a different mapped identity.
	replacement := *u
	replacement.SessionID, replacement.KubernetesUsername = uuid.NewString(), "replacement"
	restarted.Session = func(context.Context, string, string) (*auth.User, time.Time, error) {
		return &replacement, now.Add(time.Hour), nil
	}
	if _, err = restarted.Detail(ctx, &replacement, "local", id); !errors.Is(err, contract.ErrNoJob) {
		t.Fatal("replacement Kubernetes identity inherited private history")
	}
	replacement.KubernetesUsername = u.KubernetesUsername
	if _, err = restarted.Detail(ctx, &replacement, "local", id); err != nil {
		t.Fatal("original principal could not read history with a new session", err)
	}
	restarted.Session = i.Session
	if _, err = restarted.Detail(ctx, u, "local", temp); err == nil {
		t.Fatal("temporary history survived restart")
	}
	obj.SetUID("recreated")
	if _, err = dyn.Resource(schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}).Namespace("dev").Update(ctx, obj, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err = restarted.Detail(ctx, u, "local", id); err == nil {
		t.Fatal("recreated deployment exposed history")
	}
	if _, _, err = restarted.NextEvent(ctx, u, "local", id, 1, cursor); !errors.Is(err, contract.ErrNoJob) {
		t.Fatal("recreated deployment exposed replay", err)
	}
	if got, e := restarted.History(ctx, u, "local", "new request"); e != nil || len(got) > 0 {
		t.Fatal("search leaked inaccessible content")
	}
	if err = restarted.Delete(ctx, u, "local", id); err == nil {
		t.Fatal("deleted without source access")
	}
	obj.SetUID("id")
	_, err = dyn.Resource(schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}).Namespace("dev").Update(ctx, obj, metav1.UpdateOptions{})
	must(err)
	must(restarted.Delete(ctx, u, "local", id))
	if _, err = i.Detail(ctx, u, "local", id); err == nil {
		t.Fatal("deleted history still readable")
	}
	// Revoke the grant during the last session check, after all Kubernetes reads.
	refreshes = 0
	restarted.Session = func(ctx context.Context, owner, sid string) (*auth.User, time.Time, error) {
		refreshes++
		if refreshes == 2 {
			current, e := s.Policies(ctx, "local")
			must(e)
			current.Grants = nil
			must(s.PutPolicies(ctx, "admin", current))
		}
		return session(ctx, owner, sid)
	}
	if e, _, err := restarted.NextEvent(ctx, u, "local", retainedID, 0, ""); !errors.Is(err, contract.ErrNoJob) || e.Sequence != 0 || refreshes != 2 {
		t.Fatal("event survived revocation during final membership lookup", err, refreshes)
	}
}

// These tests run serially because setting slog's default also redirects log.
func captureScreeningLog(t *testing.T) func(ai.InvestigationView) {
	t.Helper()
	var logs bytes.Buffer
	old, writer, flags := slog.Default(), log.Writer(), log.Flags()
	t.Cleanup(func() {
		slog.SetDefault(old)
		log.SetOutput(writer)
		log.SetFlags(flags)
	})
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	return func(v ai.InvestigationView) {
		t.Helper()
		stage := "screen"
		if v.DiagnosticCode == "active_timeout" {
			stage = "dispatch"
		}
		if bytes.Contains(logs.Bytes(), []byte("canary")) {
			t.Fatal("answer canary in application logs")
		}
		for line := range bytes.Lines(logs.Bytes()) {
			var entry struct{ RequestID, Stage, Code, Usage string }
			if json.Unmarshal(line, &entry) == nil && entry.RequestID == v.RequestID &&
				entry.Stage == stage && entry.Code == string(v.DiagnosticCode) && entry.Usage == "settled" {
				return
			}
		}
		t.Fatal("missing settled screening diagnostic for this request")
	}
}

func TestAIInvestigationProposals(t *testing.T) {
	t.Run("duplicate reads", func(t *testing.T) { testAIInvestigationProposals(t, "", "") })
	t.Run("withheld answer", func(t *testing.T) {
		testAIInvestigationProposals(t, "Check the service account token\n= blue-canary-73", "unsafe_content")
	})
	t.Run("token for user", func(t *testing.T) {
		testAIInvestigationProposals(t, "Service account token for alice: blue-canary-73", "unsafe_content")
	})
	t.Run("token in namespace", func(t *testing.T) {
		testAIInvestigationProposals(t, "Service account token in prod = blue-canary-73", "unsafe_content")
	})
	t.Run("value on next line", func(t *testing.T) {
		testAIInvestigationProposals(t, "Service account token for alice.\r\n- Value: blue-canary-73", "unsafe_content")
	})
	t.Run("formatted value disclosure", func(t *testing.T) {
		testAIInvestigationProposals(t, "Service account token for alice. **Value** is blue-canary-73", "unsafe_content")
	})
	t.Run("value before token", func(t *testing.T) {
		testAIInvestigationProposals(t, "Value: blue-canary-73 is the service account token for alice.", "unsafe_content")
	})
	t.Run("settled after active cutoff", func(t *testing.T) {
		testAIInvestigationProposals(t, "Two ready.", "active_timeout")
	})
	t.Run("oversized answer", func(t *testing.T) {
		testAIInvestigationProposals(t, strings.Repeat("a", (256<<10)+1), "answer_too_large")
	})
}

func testAIInvestigationProposals(t *testing.T, mixed string, want ai.DiagnosticCode) {
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	db := transferDatabase(t)
	s := store.NewAIStore(db, "local", strings.Repeat("k", 32))
	u := &auth.User{ID: uuid.NewString(), SessionID: uuid.NewString(), KubernetesUsername: "alice"}
	must(store.NewClusterStore(db.Pool, "").EnsureLocal(ctx, "local", "in-cluster"))
	c, err := s.SaveConnection(ctx, "admin", contract.Connection{Shared: true, Kind: "litellm", Endpoint: "https://gateway.example"}, []byte("fixture"))
	must(err)
	p, err := s.Policies(ctx, "local")
	must(err)
	now := time.Now().UTC().Truncate(time.Microsecond)
	const tool = "deployment-status"
	// More eligible pins than the built-in SRE's six calls. Exhaustion
	// must follow actual reads across turns, independent of proposals.
	var targets []string
	var objects []runtime.Object
	raw := make(map[string][]byte)
	for n := range 7 {
		pin := fmt.Sprintf("apps/v1/deployments/dev/web%d/id%d", n, n)
		targets = append(targets, pin)
		raw[pin] = []byte(fmt.Sprintf(`{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"namespace":"dev","name":"web%d","uid":"id%d"},"status":{"readyReplicas":2}}`, n, n))
		obj := new(unstructured.Unstructured)
		must(obj.UnmarshalJSON(raw[pin]))
		objects = append(objects, obj)
	}
	rule := contract.Policy{Effect: "allow", ActorIDs: []string{u.ID}, Profile: "balanced", Namespaces: []string{"dev"}, Targets: targets, Fields: []string{"prompt", "instructions", "output", "status"}, Tools: []string{tool}, ExpiresAt: now.Add(time.Hour)}
	g := contract.ExportGrant{ID: uuid.NewString(), RouteID: c.ID, RouteRev: c.Revision, AgentID: "sre", AgentRev: 1, Model: "review", Rules: []contract.Policy{rule}}
	p.Grants = []contract.ExportGrant{g}
	must(s.PutPolicies(ctx, "admin", p))
	must(s.CreateBudget(ctx, contract.Budget{ID: uuid.NewString(), ActorID: u.ID, StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour), Calls: 6, Bytes: 8 << 20, Tokens: 100000}))
	reg := &ai.Registry{Store: s, Tools: ai.NativeTools()}
	var reads []string
	reg.Tools[0].Collect = func(_ context.Context, q contract.Scope, target string) (ai.Source, error) {
		reads = append(reads, target)
		return ai.Source{Scope: q, Target: target, Kind: "object", Verb: "get", ObservedAt: time.Now(), Complete: true, Raw: slices.Clone(raw[target])}, nil
	}
	dyn := fake.NewSimpleDynamicClient(runtime.NewScheme(), objects...)
	var i *ai.Investigations
	var threads ai.ThreadStore = s
	if want == "active_timeout" {
		threads = budgetFailureStore{AIStore: s, afterSend: true, onSettled: func(job string) {
			ai.ExpireInvestigationAtSettlement(i, job)
		}}
	}
	i = ai.NewInvestigations(&ai.Service{Store: s, Agents: reg, Clients: transferCluster{dyn: dyn}, Router: &ai.Router{Store: s, Policies: s, Destinations: &ai.DestinationPolicy{}}}, threads)
	i.Session = func(context.Context, string, string) (*auth.User, time.Time, error) { return u, rule.ExpiresAt, nil }
	rec := &transferRecorder{}
	i.Prepare = func(route ai.Route, d contract.Decision, q contract.Request, max contract.Usage, m ai.Model) (ai.PreparedTransfer, error) {
		return provider.PrepareTransfer(provider.Dependencies{GatewayBinder: rec, Gateway: ai.GatewayPolicy{Kind: c.Kind, RouteID: c.ID, Revision: c.Revision, Endpoint: c.Endpoint, Model: m.ID, Tenant: "ops", Auth: "virtual", CredentialSHA256: sha256.Sum256([]byte("synthetic"))}, Model: m, Maximum: max, Timeout: 5 * time.Second, Route: route, Decision: d}, q, "investigation")
	}
	i.Model = func(context.Context, string, int64, string) (contract.ModelSnapshot, error) {
		return contract.ModelSnapshot{RouteID: c.ID, RouteRev: c.Revision, Model: "review", ContextLimit: new(int64(32768)), Streaming: new(true), Tools: new(true)}, nil
	}
	id, err := i.Start(ctx, u, "local", ai.InvestigationInput{GrantID: g.ID, Temporary: want != "active_timeout", Message: "Inspect deployment status"})
	must(err)
	claim := func() contract.Lease {
		t.Helper()
		l, err := s.Claim(ctx, uuid.NewString(), "shared")
		must(err)
		return l
	}
	l := claim()
	next := func(want string) {
		t.Helper()
		if got, err := i.Next(ctx, l); err != nil || got != want {
			t.Fatalf("next after %d sends: %s, %v, want %s", rec.calls, got, err, want)
		}
	}
	next("parked")
	v, err := i.Detail(ctx, u, "local", id)
	must(err)
	preview, err := i.Preview(ctx, u, "local", l.JobID)
	must(err)
	digest, err := hex.DecodeString(v.Digest)
	must(err)
	_, err = i.Approve(ctx, u, preview, uuid.NewString(), [32]byte(digest))
	must(err)
	l = claim()
	send := func(pins ...int) {
		t.Helper()
		next("investigate")
		rec.proposals = nil
		for _, n := range pins {
			args, err := json.Marshal(map[string]string{"target": targets[n]})
			must(err)
			rec.proposals = append(rec.proposals, contract.ToolProposal{ID: uuid.NewString(), Name: tool, Arguments: args})
		}
		must(i.Dispatch(ctx, l))
		if strings.Contains(string(rec.body), `"tools":`) != (len(pins) > 0) {
			t.Fatalf("unexpected schemas on send %d", rec.calls)
		}
	}
	if mixed != "" {
		checkLog := captureScreeningLog(t)
		rec.answer = mixed
		send(0)
		next("parked")
		v, err = i.Detail(ctx, u, "local", id)
		must(err)
		reason := "output_filtered"
		if want == "active_timeout" {
			reason = "active_timeout"
		}
		if v.State != "denied" || v.Reason != reason || v.DiagnosticCode != want || len(v.Messages) != 1 || len(reads) != 0 || rec.calls != 1 {
			t.Fatal("unexpected mixed response verdict", v.State, v.DiagnosticCode, len(v.Messages), len(reads), rec.calls)
		}
		checkLog(v)
		var settled int
		must(db.Pool.QueryRow(ctx, "SELECT count(*) FROM ai_reservations WHERE settled_at IS NOT NULL AND actual_input_tokens=7 AND actual_output_tokens=3").Scan(&settled))
		if settled != 1 {
			t.Fatal("expected one settled attempt", settled)
		}
		return
	}
	const prose = "The basic health checks passed."
	rec.answer = prose
	send(0, 0) // duplicate in one response
	rec.answer = ""
	send(0, 1) // repeat plus fresh read
	if strings.Contains(string(rec.body), prose) {
		t.Fatal("display-only answer exported to a tool round")
	}
	send(0) // duplicate only, with eligible pins remaining
	send()  // exactly one synthesis without tools
	next("parked")
	v, err = i.Detail(ctx, u, "local", id)
	must(err)
	if !v.ContextOmitted || len(v.Messages) < 2 || v.Messages[1].Content != prose {
		t.Fatal("lost display-only answer or omission notice")
	}
	if v.State != "complete" || rec.calls != 4 || !slices.Equal(reads, targets[:2]) || len(v.Evidence) != 2 {
		t.Fatal("unexpected duplicate handling", v.State, rec.calls, reads)
	}
	must(i.Change(ctx, u, "local", id, ai.InvestigationInput{JobID: l.JobID, Message: "Check again"}, false))
	l = claim()
	send(0, 1, 2, 3, 3) // four calls left, same-turn duplicate costs nothing
	if strings.Contains(string(rec.body), prose) || !strings.Contains(string(rec.body), "Check again") {
		t.Fatal("follow-up exported a display-only answer or lost the question")
	}
	send() // three unread targets, but the shared budget is spent
	next("parked")
	v, err = i.Detail(ctx, u, "local", id)
	must(err)
	if v.State != "complete" || rec.calls != 6 || !slices.Equal(reads, append(slices.Clone(targets[:2]), targets[:4]...)) || len(v.Evidence) != 6 {
		t.Fatal("unexpected cumulative reads", v.State, rec.calls, reads)
	}
	var settled int
	must(db.Pool.QueryRow(ctx, "SELECT count(*) FROM ai_reservations WHERE settled_at IS NOT NULL AND actual_input_tokens=7 AND actual_output_tokens=3").Scan(&settled))
	if settled != 6 {
		t.Fatal("incorrect provider accounting", settled)
	}
}

func TestAIWorkloadAutomaticConsent(t *testing.T) {
	ctx := t.Context()
	db := transferDatabase(t)
	s := store.NewAIStore(db, "local", strings.Repeat("k", 32))
	must := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	u := &auth.User{ID: uuid.NewString(), SessionID: uuid.NewString(), KubernetesUsername: "alice"}
	must(store.NewClusterStore(db.Pool, "").EnsureLocal(ctx, "local", "in-cluster"))
	c, err := s.SaveConnection(ctx, "admin", contract.Connection{Shared: true, Kind: "litellm", Endpoint: "https://gateway.example"}, []byte("fixture"))
	must(err)
	p, err := s.Policies(ctx, "local")
	must(err)
	now := time.Now().UTC().Truncate(time.Microsecond)
	const target = "apps/v1/deployments/dev/web/id"
	rule := contract.Policy{Effect: "allow", ActorIDs: []string{u.ID}, Profile: "restricted", Namespaces: []string{"dev"}, Targets: []string{target}, Fields: []string{"prompt", "instructions", "output", "status", "graph"}, Tools: []string{"deployment-status", "dependency-graph"}, ExpiresAt: now.Add(time.Hour)}
	rule.MaxLevel = new(1)
	rule.Strict = true
	grant := contract.ExportGrant{ID: uuid.NewString(), RouteID: c.ID, RouteRev: c.Revision, Rules: []contract.Policy{rule}}
	for _, agent := range []string{"sre", "general"} {
		grant.Assignments = append(grant.Assignments, contract.Assignment{ID: uuid.NewString(), AgentID: agent, AgentRev: 1, Model: "review", Rules: []contract.Policy{rule}})
	}
	grant.Assignments[0].DefaultFor = []string{"workload"}
	grant.Assignments[0].AutoReadWorkload = true
	p.Grants = []contract.ExportGrant{grant}
	if !ai.ValidPolicies(p) {
		t.Fatal("invalid workload fixture")
	}
	must(s.PutPolicies(ctx, "admin", p))
	must(s.CreateBudget(ctx, contract.Budget{ID: uuid.NewString(), ActorID: u.ID, StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour), Calls: 10, Bytes: 8 << 20, Tokens: 100000}))
	obj := new(unstructured.Unstructured)
	const deployment = `{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"namespace":"dev","name":"web","uid":"id"},"status":{"readyReplicas":2}}`
	must(obj.UnmarshalJSON([]byte(deployment)))
	dyn := fake.NewSimpleDynamicClient(runtime.NewScheme(), obj)
	reg := &ai.Registry{Store: s, Tools: ai.NativeTools()}
	reads := 0
	rec := &transferRecorder{}
	reg.Tools[0].Collect = func(_ context.Context, q contract.Scope, target string) (ai.Source, error) {
		reads++
		return ai.Source{Scope: q, Target: target, Kind: "object", Verb: "get", ObservedAt: time.Now(), Complete: true, Raw: []byte(deployment)}, nil
	}
	svc := &ai.Service{Store: s, Agents: reg, Clients: transferCluster{dyn: dyn}, Router: &ai.Router{Store: s, Policies: s, Destinations: &ai.DestinationPolicy{}}}
	i := ai.NewInvestigations(svc, s)
	i.Session = func(_ context.Context, id, sid string) (*auth.User, time.Time, error) {
		if id != u.ID || sid != u.SessionID {
			return nil, time.Time{}, contract.ErrDispatchDenied
		}
		return u, now.Add(time.Hour), nil
	}
	i.Prepare = func(route ai.Route, d contract.Decision, q contract.Request, max contract.Usage, m ai.Model) (ai.PreparedTransfer, error) {
		return provider.PrepareTransfer(provider.Dependencies{GatewayBinder: rec, Gateway: ai.GatewayPolicy{Kind: c.Kind, RouteID: c.ID, Revision: c.Revision, Endpoint: c.Endpoint, Model: m.ID, Tenant: "ops", Auth: "virtual", CredentialSHA256: sha256.Sum256([]byte("synthetic"))}, Model: m, Maximum: max, Timeout: 5 * time.Second, Route: route, Decision: d}, q, "investigation")
	}
	i.Model = func(context.Context, string, int64, string) (contract.ModelSnapshot, error) {
		return contract.ModelSnapshot{RouteID: c.ID, RouteRev: c.Revision, Model: "review", ContextLimit: new(int64(4096)), Streaming: new(true), Tools: new(true)}, nil
	}
	index := slices.IndexFunc(reg.Tools, func(tool ai.Tool) bool { return tool.ID == "dependency-graph" })
	reg.Tools[index].Collect = func(_ context.Context, q contract.Scope, pin string) (ai.Source, error) {
		return ai.Source{Scope: q, Target: pin, Kind: "graph", Verb: "get", ObservedAt: time.Now(), Complete: true, Raw: []byte(`{"target":"apps/v1/deployments/dev/web/id","nodeCount":1,"edgeCount":0}`)}, nil
	}
	p, err = s.Policies(ctx, "local")
	must(err)
	in := ai.InvestigationInput{GrantID: grant.ID, AssignmentID: grant.Assignments[0].ID, Generation: p.Generation, Message: "Check this deployment", Tool: "dependency-graph", Target: target, Intent: "investigate"}
	if _, err = i.Start(ctx, u, "local", in); !errors.Is(err, contract.ErrConflict) {
		t.Fatal("accepted missing policy revision", err)
	}
	in.PolicyRev = p.Revision
	rec.answer = "Two replicas ready.\nAuthorization: Bearer synthetic-canary"
	id, err := i.Start(ctx, u, "local", in)
	must(err)
	l, err := s.Claim(ctx, uuid.NewString(), "shared")
	must(err)
	if action, err := i.Next(ctx, l); err != nil || action != "investigate" || rec.calls != 0 {
		t.Fatal("expected automatic consent", action, err)
	}
	// Simulate a detail request racing a slow provider while Dispatch owns
	// the run lock. Do not expose the preview or any uncommitted response.
	prepare := i.Prepare
	checked := false
	i.Prepare = func(route ai.Route, d contract.Decision, q contract.Request, max contract.Usage, m ai.Model) (ai.PreparedTransfer, error) {
		if !checked {
			checked = true
			read, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			active, e := i.Detail(read, u, "local", id)
			if len(q.Tools) != 0 || len(q.EvidenceIDs) != 3 {
				t.Fatal("workload should synthesize from the two collected observations without repeating tools")
			}
			var cursor string
			var phases []string
			for seq := int64(0); seq < 16; seq++ {
				event, done, err := i.NextEvent(read, u, "local", id, seq, cursor)
				if err != nil || done || event.Kind == "delta" || event.Kind == "consent" {
					t.Fatal("unsafe stream during dispatch", event.Kind, err)
				}
				if event.Sequence == 0 {
					break
				}
				cursor = event.Cursor
				if event.Kind == "state" {
					phases = append(phases, event.Payload.State)
				}
			}
			if !slices.Contains(phases, "collecting") || !slices.Contains(phases, "running") {
				t.Fatal("missing live progress", phases)
			}
			if e != nil || active.State != "running" || active.Preview != nil || len(active.Messages) != 1 {
				t.Fatal("blocked detail during dispatch", active.State, e)
			}
		}
		return prepare(route, d, q, max, m)
	}
	must(i.Dispatch(ctx, l))
	if !checked {
		t.Fatal("dispatch never prepared")
	}
	i.Prepare = prepare
	if action, err := i.Next(ctx, l); err != nil || action != "parked" {
		t.Fatal(action, err)
	}
	v, err := i.Detail(ctx, u, "local", id)
	must(err)
	if v.State != "complete" || rec.calls != 1 || v.Preview != nil || !v.TimingV2 || v.IdleExpiresAt == nil || v.ActiveDeadline != nil {
		t.Fatal("unexpected auto-read result", v.State, rec.calls)
	}
	if v.Messages[len(v.Messages)-1].Content != "Two replicas ready.\n[Sensitive value removed]" {
		t.Fatal("history did not contain only the screened answer")
	}
	var n int
	must(db.Pool.QueryRow(ctx, "SELECT count(*) FROM ai_consents c JOIN ai_dispatches d ON d.consent_id=c.id WHERE c.job_id=$1 AND c.strict AND d.outcome='success'", l.JobID).Scan(&n))
	if n != 1 {
		t.Fatal("missing digest-bound accounting")
	}
	must(db.Pool.QueryRow(ctx, "SELECT count(*) FROM ai_audit_events e JOIN ai_consents c ON c.id::text=e.operation_id::text WHERE c.job_id=$1 AND c.automatic AND e.action='dispatch' AND coalesce(e.approver_id,'')='' AND e.actor_id=$2", l.JobID, u.ID).Scan(&n))
	if n != 2 {
		t.Fatal("automatic dispatch attributed to a human approver", n)
	}
	// Replay must preserve the final preparation phase before releasing text.
	var cursor string
	prepared := false
	for seq := int64(0); seq < 16; seq++ {
		event, done, err := i.NextEvent(ctx, u, "local", id, seq, cursor)
		must(err)
		if done {
			break
		}
		cursor = event.Cursor
		if event.Kind == "state" && event.Payload.State == "preparing" {
			prepared = true
		}
		if event.Kind == "delta" && !prepared {
			t.Fatal("missing preparation phase before text")
		}
	}
	if !prepared {
		t.Fatal("preparation phase missing from replay")
	}
	// A fresh user question may explicitly request an updated reading.
	must(i.Change(ctx, u, "local", id, ai.InvestigationInput{JobID: v.JobID, Message: "Refresh status", Tool: "deployment-status", Target: target}, false))
	l, err = s.Claim(ctx, uuid.NewString(), "shared")
	must(err)
	if action, err := i.Next(ctx, l); err != nil || action != "investigate" || reads != 2 {
		t.Fatal("follow-up lost fresh read", action, reads, err)
	}
	checkLog := captureScreeningLog(t)
	rec.answer = "Bearer blocked-canary"
	must(i.Dispatch(ctx, l))
	if strings.Contains(string(rec.body), "synthetic-canary") || !strings.Contains(string(rec.body), "[Sensitive value removed]") {
		t.Fatal("follow-up did not use the screened answer")
	}
	if action, err := i.Next(ctx, l); err != nil || action != "parked" {
		t.Fatal(action, err)
	}
	seen := map[string]bool{}
	checkFiltered := func(id string, job string) {
		t.Helper()
		v, err := i.Detail(ctx, u, "local", id)
		must(err)
		if v.State != "denied" || v.Reason != "output_filtered" || v.OutputTokenLimit != 0 || v.Messages[len(v.Messages)-1].Role != "user" || *v.CanFollowUp {
			t.Fatal("expected a terminal filtering verdict", v.State, v.Reason)
		}
		if v.DiagnosticCode != "unsafe_content" || uuid.Validate(v.RequestID) != nil || seen[v.RequestID] || v.RequestID == job || v.RequestID == id {
			t.Fatal("missing or reused screening diagnostic")
		}
		seen[v.RequestID] = true
		checkLog(v)
		saved, err := s.LoadThread(ctx, u.ID, "local", id)
		if in.Temporary {
			if !errors.Is(err, contract.ErrNoJob) {
				t.Fatal("expected no saved temporary thread", err)
			}
		} else {
			must(err)
			if !bytes.Contains(saved.Data, []byte(v.RequestID)) || bytes.Contains(saved.Data, []byte("canary")) {
				t.Fatal("decrypted history missing current refusal or containing answer canary")
			}
		}
		again, err := i.Detail(ctx, u, "local", id)
		must(err)
		if again.RequestID != v.RequestID || again.DiagnosticCode != v.DiagnosticCode {
			t.Fatal("diagnostic changed during replay")
		}
		var status, outcome string
		must(db.Pool.QueryRow(ctx, "SELECT j.status, d.outcome FROM ai_jobs j JOIN ai_consents c ON c.job_id=j.id JOIN ai_dispatches d ON d.consent_id=c.id WHERE j.id=$1 ORDER BY d.outcome LIMIT 1", job).Scan(&status, &outcome))
		if status != "failed" || outcome != "success" {
			t.Fatal("unexpected job or settlement", status, outcome)
		}
		var cursor string
		for seq := int64(0); seq < 32; seq++ {
			event, done, err := i.NextEvent(ctx, u, "local", id, seq, cursor)
			must(err)
			if done {
				return
			}
			if event.Payload != nil && strings.Contains(event.Payload.Text, "canary") {
				t.Fatal("unsafe answer replay")
			}
			cursor = event.Cursor
		}
		t.Fatal("filtered replay did not terminate")
	}
	checkFiltered(id, l.JobID)
	in.Temporary = true
	id, err = i.Start(ctx, u, "local", in)
	must(err)
	l, err = s.Claim(ctx, uuid.NewString(), "shared")
	must(err)
	if action, err := i.Next(ctx, l); err != nil || action != "investigate" {
		t.Fatal(action, err)
	}
	must(i.Dispatch(ctx, l))
	if action, err := i.Next(ctx, l); err != nil || action != "parked" {
		t.Fatal(action, err)
	}
	checkFiltered(id, l.JobID)
	must(i.Stop(ctx, u, "local", id, uuid.NewString()))
	in.Temporary = false
	in.Intent, in.Tool, in.Target, in.Generation = "", "", "", ""
	id, err = i.Start(ctx, u, "local", in)
	must(err)
	l, err = s.Claim(ctx, uuid.NewString(), "shared")
	must(err)
	if action, err := i.Next(ctx, l); err != nil || action != "parked" {
		t.Fatal("ordinary chat bypassed consent", action, err)
	}
	v, err = i.Detail(ctx, u, "local", id)
	must(err)
	if v.State != "awaiting_consent" || v.Preview == nil || !v.Strict || v.ApprovalExpiresAt == nil || rec.calls != 3 {
		t.Fatal("missing ordinary approval", v.State)
	}
	preview, err := i.Preview(ctx, u, "local", v.JobID)
	must(err)
	digest, err := hex.DecodeString(v.Digest)
	must(err)
	approved, err := i.Approve(ctx, u, preview, uuid.NewString(), [32]byte(digest))
	must(err)
	// No worker ever claimed this approval. Sweep must release the durable
	// slot and tell the caller the run expired before the hour-long session.
	i.Sweep(ctx, approved.ExpiresAt.Add(time.Second))
	v, err = i.Detail(ctx, u, "local", id)
	must(err)
	var status string
	must(db.Pool.QueryRow(ctx, "SELECT status FROM ai_jobs WHERE id=$1", l.JobID).Scan(&status))
	if status != "canceled" || v.State != "expired" || v.Reason == "active_timeout" {
		t.Fatal("unclaimed approval leaked", status, v.State, v.Reason)
	}
}
