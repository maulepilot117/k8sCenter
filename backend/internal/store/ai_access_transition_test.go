package store

import (
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
)

func TestAccessTransition(t *testing.T) {
	ctx := t.Context()
	m, pool := migrationScratchDB(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(m.Migrate(66))
	must(NewClusterStore(pool, "").EnsureLocal(ctx, "local", "in-cluster"))
	s := NewAIStore(&DB{Pool: pool}, "local", testAIKey)
	c, err := s.SaveConnection(ctx, "admin", contract.Connection{Shared: true, Kind: "lm-studio", Endpoint: "https://studio.example/v1"}, []byte("test credential"))
	must(err)
	p, err := s.Policies(ctx, "local")
	must(err)
	r := contract.Policy{Effect: "allow", ActorIDs: []string{"reader"}, Namespaces: []string{"kc"}, Targets: []string{"apps/v1/deployments/kc/frontend/uid", "apps/v1/deployments/kc/api/uid2"}, Profile: "restricted", Strict: true, Fields: []string{"prompt", "instructions", "output", "graph", "status"}, Tools: []string{"dependency-graph", "deployment-status"}, ExpiresAt: time.Now().UTC().Add(time.Hour)}
	a := contract.Assignment{ID: uuid.NewString(), AgentID: uuid.NewString(), AgentRev: 1, Model: "meta/muse-glimmer-1.5", Rules: []contract.Policy{r}}
	a.Rules[0].Targets = r.Targets[:1]
	g := contract.ExportGrant{ID: uuid.NewString(), RouteID: c.ID, RouteRev: c.Revision, Rules: []contract.Policy{r}, Assignments: []contract.Assignment{a}}
	otherRoute, err := s.SaveConnection(ctx, "admin", contract.Connection{Shared: true, Kind: "litellm", Endpoint: "https://gateway.example"}, []byte("test"))
	must(err)
	legacy := contract.ExportGrant{ID: uuid.NewString(), RouteID: otherRoute.ID, RouteRev: 1, AgentID: "sre", AgentRev: 1, Model: "other", Rules: []contract.Policy{r}}
	p.Grants = []contract.ExportGrant{g, legacy}
	must(s.PutPolicies(ctx, "admin", p))
	must(ImportAIModel(ctx, pool, AIModelReport{ConnectionID: c.ID, ConnectionRevision: c.Revision, Kind: c.Kind, Model: a.Model, Streaming: new(true), Tools: new(true), ContextLimit: new(int64(8192)), ObservedAt: time.Now().UTC()}))
	scope := contract.Scope{ActorID: "reader", ClusterID: "local", BindingID: p.BindingID, Generation: p.Generation, PolicyRev: 1, AgentID: a.AgentID, AgentRev: 1, RouteID: c.ID, RouteRev: c.Revision, Model: a.Model, AssignmentID: a.ID, Intent: "investigate", AgentPin: uuid.NewString(), ExpiresAt: r.ExpiresAt}
	agent := contract.AgentRevision{ID: a.AgentID, OwnerID: "admin", PublisherID: "admin", OperationID: uuid.NewString(), Revision: 1, State: "published", Action: "publish", Config: contract.AgentConfig{
		Name: "Local SRE", ClusterID: "local", BindingID: p.BindingID, RouteID: c.ID, RouteRev: c.Revision, Model: a.Model, Profile: r.Profile, Namespaces: r.Namespaces, ActorIDs: r.ActorIDs, Fields: r.Fields, MaxLevel: 1, MaxSeconds: 600,
		Tools: []contract.ToolRef{{ID: "dependency-graph", Version: 1}, {ID: "deployment-status", Version: 1}},
	}}
	_, err = s.SaveAgent(ctx, agent, 0, scope)
	must(err)
	b := contract.Budget{ID: uuid.NewString(), BindingID: p.BindingID, StartsAt: time.Now().Add(-2 * time.Hour), EndsAt: time.Now().Add(-time.Hour), Calls: 25, Bytes: 5000000, Tokens: 1024000}
	must(s.CreateBudget(ctx, b))
	must(m.Migrate(67))
	req := contract.AccessTransitionRequest{GrantID: g.ID, AssignmentID: a.ID}
	validate := contract.TransitionChecks{
		ValidPolicies: func(contract.PolicySet) bool { return true },
		Tools:         func(_ contract.AgentConfig, tools, _ []string) []string { return tools },
	}
	preview := func() contract.AccessTransitionPreview {
		t.Helper()
		v, err := s.PreviewAccessTransition(ctx, "admin", "local", req, validate)
		must(err)
		return v
	}
	request := func(v contract.AccessTransitionPreview) contract.AccessTransitionApply {
		return contract.AccessTransitionApply{AccessTransitionRequest: v.AccessTransitionRequest, OperationID: contract.PolicyOperationID(uuid.NewString()), PolicyRev: v.PolicyRev, RouteRev: v.RouteRev, ExpiresAt: v.ExpiresAt, Digest: v.Digest, Confirmed: v.Changes}
	}
	apply := func(q contract.AccessTransitionApply) error {
		_, err := s.ApplyAccessTransition(ctx, "admin", "local", q, validate)
		return err
	}
	old := preview()
	reserve := func() (string, error) {
		attempt := contract.DispatchAttempt{AttemptID: uuid.NewString(), Consent: contract.Consent{GrantID: g.ID, Purpose: "investigation", ID: uuid.NewString(), Scope: scope}}
		usage := contract.Usage{Bytes: 1000, BytesKnown: true, InputTokens: 100, InputKnown: true, OutputTokens: 4096, OutputKnown: true}
		err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			if err := dispatchAudit(ctx, tx, attempt, contract.Usage{}, ""); err != nil {
				return err
			}
			return s.reserveBudget(ctx, tx, attempt.AttemptID, scope, usage, &attempt.Consent)
		})
		return attempt.AttemptID, err
	}
	if _, err := reserve(); !errors.Is(err, contract.ErrBudgetExceeded) {
		t.Fatal("expired window bypass before review", err)
	}
	if len(old.Changes) != 0 || !old.After.Strict || len(old.After.Targets) != 1 || !old.After.BudgetRequired || len(old.After.Budgets) != 1 {
		t.Fatalf("changed on upgrade: %+v", old)
	}
	req.Changes = []string{"automatic-workload", "optional-budget", "parent-targets"}
	expanded := preview()
	if !expanded.After.AutomaticWorkload || len(expanded.After.Targets) != 2 || expanded.After.BudgetRequired {
		t.Fatalf("invalid preview %+v", expanded)
	}
	q := request(expanded)
	if _, err := s.ApplyAccessTransition(ctx, "other", "local", q, validate); !errors.Is(err, contract.ErrConflict) {
		t.Fatal("actor replay", err)
	}
	oldExpiry := q
	oldExpiry.ExpiresAt = time.Now().Add(-time.Minute)
	if err := apply(oldExpiry); !errors.Is(err, contract.ErrConflict) {
		t.Fatal("expired preview", err)
	}
	partial := q
	partial.Confirmed = partial.Confirmed[:1]
	if err := apply(partial); err == nil {
		t.Fatal("partial confirmation")
	}
	must(apply(q))
	must(apply(q))
	stolen := request(old)
	stolen.OperationID = q.OperationID
	if err := apply(stolen); !errors.Is(err, contract.ErrConflict) {
		t.Fatal("operation reuse", err)
	}
	if err := apply(request(old)); !errors.Is(err, contract.ErrConflict) {
		t.Fatal("stale preview", err)
	}
	effective, err := s.Policies(ctx, "local")
	must(err)
	original, err := s.BasePolicies(ctx, "local")
	must(err)
	selection := func(p contract.PolicySet) contract.Assignment {
		t.Helper()
		other, _, err := selectedAccess(p, accessKey{Grant: legacy.ID})
		must(err)
		if !reflect.DeepEqual(other, legacy) {
			t.Fatal("changed unrelated grant")
		}
		_, choice, err := selectedAccess(p, accessKey{g.ID, a.ID})
		must(err)
		return choice
	}
	if effective.Revision != 2 || !selection(effective).AutoReadWorkload || selection(original).AutoReadWorkload {
		t.Fatal("revision or overlay")
	}
	markers, err := s.ListAccessTransitions(ctx, "local")
	must(err)
	if len(markers) != 1 || markers[0].Endpoint != c.Endpoint || markers[0].PolicyRev != 2 {
		t.Fatal(markers)
	}
	scope.PolicyRev = effective.Revision
	// Rotation must preserve the review inside the authenticated grant.
	path := filepath.Join(t.TempDir(), "keys.json")
	replaceAIRing(t, path, ringBoth)
	s, err = NewAIStoreWithKeyFile(s.db, "local", path)
	must(err)
	_, err = s.RewrapGrants(ctx, 10)
	must(err)
	current, err := s.Policies(ctx, "local")
	must(err)
	if !reflect.DeepEqual(effective, current) {
		t.Fatal("rotation lost reviewed restrictions")
	}
	var sealed []byte
	must(pool.QueryRow(ctx, "SELECT ciphertext FROM ai_export_grants WHERE id=$1", g.ID).Scan(&sealed))
	_, err = pool.Exec(ctx, "UPDATE ai_export_grants SET ciphertext=(SELECT ciphertext FROM ai_export_grants WHERE id=$1) WHERE id=$2", legacy.ID, g.ID)
	must(err)
	if _, err := s.Policies(ctx, "local"); !errors.Is(err, errAIRecord) {
		t.Fatal("tampered permissions", err)
	}
	if _, err := reserve(); !errors.Is(err, errAIRecord) {
		t.Fatal("tampered grant budget", err)
	}
	_, err = pool.Exec(ctx, "UPDATE ai_export_grants SET ciphertext=$1 WHERE id=$2", sealed, g.ID)
	must(err)
	checkBudget := func(q contract.Scope, want bool) {
		t.Helper()
		must(pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			got, err := s.reviewedBudgetOptional(ctx, tx, contract.Consent{GrantID: g.ID, Purpose: "investigation", Scope: q})
			if err == nil && got != want {
				t.Fatalf("optional=%v want=%v", got, want)
			}
			return err
		}))
	}
	checkBudget(scope, true)
	attempt, err := reserve()
	must(err)
	must(s.Settle(ctx, attempt, contract.Usage{Bytes: 900, BytesKnown: true, InputTokens: 100, InputKnown: true, OutputTokens: 2980, OutputKnown: true}))
	other := scope
	other.Intent = "chat"
	checkBudget(other, false)
	other = scope
	other.AssignmentID = uuid.NewString()
	checkBudget(other, false)
	other = scope
	other.AgentRev++
	checkBudget(other, false)
	other = scope
	other.Model += "x"
	checkBudget(other, false)
	req.Reverse, req.Changes = true, nil
	// An unrelated actor's expired window has no bearing on this user's
	// admission or on what the administrator is restoring.
	unrelated := b
	unrelated.ID, unrelated.ActorID = uuid.NewString(), "another-user"
	must(s.CreateBudget(ctx, unrelated))
	checkBudget(scope, true)
	undo := preview()
	if undo.Before.BudgetRequired || len(undo.Before.Budgets) != 1 || undo.Before.Budgets[0].ID != b.ID {
		t.Fatalf("preview included an unrelated user's window: %+v", undo.Before)
	}
	if !slices.Contains(undo.Changes, "restore") || undo.After.AutomaticWorkload || !undo.After.BudgetRequired || len(undo.After.Targets) != 1 {
		t.Fatalf("restore %+v", undo)
	}
	personal := b
	personal.ID, personal.ActorID = uuid.NewString(), scope.ActorID
	must(s.CreateBudget(ctx, personal))
	checkBudget(scope, false)
	if current := preview(); !current.Before.BudgetRequired || len(current.Before.Budgets) != 2 {
		t.Fatal("personal window did not supersede optional access for the affected user")
	}
	undo = preview()
	b.ID, b.BindingID = uuid.NewString(), ""
	b.EndsAt, b.Calls = time.Now().Add(time.Hour), 1
	must(s.CreateBudget(ctx, b))
	checkBudget(scope, false)
	if _, err := reserve(); !errors.Is(err, contract.ErrBudgetExceeded) {
		t.Fatal("prior settlement lost", err)
	}
	if err := apply(request(undo)); !errors.Is(err, contract.ErrConflict) {
		t.Fatal("missed new global budget", err)
	}
	must(apply(request(preview())))
	must(apply(q))
	effective, err = s.Policies(ctx, "local")
	must(err)
	if effective.Revision != 3 || selection(effective).AutoReadWorkload {
		t.Fatal("restored old authority")
	}
	scope.PolicyRev = effective.Revision
	if _, err := reserve(); !errors.Is(err, contract.ErrBudgetExceeded) {
		t.Fatal("reversal lost prior settlement", err)
	}
	legacyReq := contract.AccessTransitionRequest{GrantID: legacy.ID}
	legacyPreview, err := s.PreviewAccessTransition(ctx, "admin", "local", legacyReq, validate)
	must(err)
	if len(legacyPreview.Available) != 0 {
		t.Fatal("legacy route allowed implicit expansion")
	}
	wrong := NewAIStore(s.db, "local", "wrong-key-which-is-long-enough-for-tests")
	if _, err := wrong.ApplyAccessTransition(ctx, "admin", "local", request(legacyPreview), validate); err == nil {
		t.Fatal("accepted unreadable policy")
	}
	// The administrative editor and a review race on the same revision.
	race := make(chan error, 2)
	go func() { race <- s.PutPolicies(ctx, "admin", effective) }()
	go func() { race <- apply(request(legacyPreview)) }()
	first, second := <-race, <-race
	if first != nil {
		first, second = second, first
	}
	if first != nil || !errors.Is(second, contract.ErrConflict) {
		t.Fatal("concurrent revision race", first, second)
	}
	base, err := s.BasePolicies(ctx, "local")
	must(err)
	must(s.PutPolicies(ctx, "admin", base))
	markers, err = s.ListAccessTransitions(ctx, "local")
	must(err)
	if len(markers) != 0 {
		t.Fatal("policy replacement reused a review")
	}
	req.Reverse = false
	retry := preview()
	if slices.Contains(retry.Available, "optional-budget") {
		t.Fatal("global budget removable")
	}
	must(apply(request(retry)))
	req.Reverse = true
	stale := preview()
	disabled := agent
	disabled.State, disabled.Action, disabled.Revision, disabled.DisableEpoch, disabled.OperationID = "disabled", "disable", 2, 1, uuid.NewString()
	_, err = s.SaveAgent(ctx, disabled, 1, contract.Scope{})
	must(err)
	if err := apply(request(stale)); !errors.Is(err, contract.ErrConflict) {
		t.Fatal("stale agent", err)
	}
	stale = preview()
	if !stale.After.Blocked || stale.After.Endpoint == "" {
		t.Fatal("revoked agent still available")
	}
	must(s.RevokeConnection(ctx, "admin", true, c.ID, c.Revision))
	if err := apply(request(stale)); !errors.Is(err, contract.ErrConflict) {
		t.Fatal("stale credential", err)
	}
	revoked := preview()
	if !revoked.After.Blocked || revoked.After.Endpoint != "" {
		t.Fatal("revoked endpoint exposed")
	}
	must(apply(request(revoked)))
	if _, err := s.Connection(ctx, "admin", c.ID, c.Revision); !errors.Is(err, contract.ErrConnectionNotFound) {
		t.Fatal("restored credential", err)
	}
	url := withDatabase(t, migrationTestBaseURL(t), pool.Config().ConnConfig.Database)
	if err := RollbackAIAccessTransitionMigration(ctx, url); !isPgError(err, "P0001") {
		t.Fatal("discarded review history", err)
	}
}

func TestAccessTransitionBlockedByDeny(t *testing.T) {
	now := time.Now()
	allow := contract.Policy{Effect: "allow", Profile: "restricted", Targets: []string{"apps/v1/deployments/dev/frontend/id"}, Namespaces: []string{"dev"}, Fields: []string{"graph"}, ExpiresAt: now.Add(time.Hour)}
	agent, _ := contract.BuiltinAgent("sre")
	checks := contract.TransitionChecks{Tools: func(_ contract.AgentConfig, tools, _ []string) []string { return tools }}
	scope := func(deny contract.Policy) contract.AccessTransitionScope {
		return accessScope(contract.PolicySet{}, contract.ExportGrant{Rules: []contract.Policy{allow}}, contract.Assignment{AgentID: agent.ID, Rules: []contract.Policy{deny}}, contract.Connection{HasCredential: true}, agent, nil, false, checks, now)
	}
	deny := contract.Policy{Effect: "deny", Targets: allow.Targets}
	if !scope(deny).Blocked {
		t.Fatal("active deny did not block the whole comparison")
	}
	deny.Groups = []string{"on-call"}
	if scope(deny).Blocked {
		t.Fatal("conditional deny marked all readers blocked")
	}
	deny.Groups = nil
	deny.ExpiresAt = now
	if scope(deny).Blocked {
		t.Fatal("expired deny blocked comparison")
	}
}
