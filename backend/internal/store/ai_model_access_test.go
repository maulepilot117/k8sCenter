package store

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
)

func TestModelForAccess(t *testing.T) {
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
	admin := &auth.User{ID: "admin", Roles: []string{"admin"}}
	template, err := s.SaveConnection(ctx, admin.ID, contract.Connection{
		Shared: true, Kind: "litellm", Endpoint: "https://gateway.example", AllowPersonal: true,
	}, []byte("test credential"))
	must(err)
	a, err := s.SaveModelAccess(ctx, admin, "local", contract.ModelAccess{
		RouteID: template.ID, RouteRev: template.Revision, Model: "meta/muse-glimmer-1.5",
		Billing: contract.SharedCredential, DataScope: contract.ModelChat, Audience: []string{"reader"},
	})
	must(err)
	scope := contract.Scope{ActorID: "reader", ClusterID: a.ClusterID, BindingID: a.BindingID, Generation: a.Generation,
		AccessID: a.ID, AccessRev: a.Revision, PolicyRev: a.PolicyRev, Model: a.Model, RouteID: a.RouteID, RouteRev: a.RouteRev}
	sparse := func() {
		t.Helper()
		got, err := s.ModelForAccess(ctx, scope)
		must(err)
		if got != (contract.ModelSnapshot{RouteID: scope.RouteID, RouteRev: scope.RouteRev, Model: scope.Model}) {
			t.Fatalf("unexpected capability evidence: %+v", got)
		}
	}
	deny := func(q contract.Scope) {
		t.Helper()
		if got, err := s.ModelForAccess(ctx, q); !errors.Is(err, contract.ErrDispatchDenied) || got != (contract.ModelSnapshot{}) {
			t.Fatalf("invalid access returned %+v, %v", got, err)
		}
	}
	sparse()
	if _, err := s.InvestigationModel(ctx, scope.RouteID, scope.RouteRev, scope.Model); !errors.Is(err, contract.ErrConnectionNotFound) {
		t.Fatal("lookup persisted a report", err)
	}
	no, limit := false, int64(2048)
	observed := time.Now().UTC().Truncate(time.Second)
	must(ImportAIModel(ctx, pool, AIModelReport{ConnectionID: a.RouteID, ConnectionRevision: a.RouteRev,
		Kind: template.Kind, Model: a.Model, ObservedAt: observed, Tools: &no, ContextLimit: &limit}))
	got, err := s.ModelForAccess(ctx, scope)
	must(err)
	if !got.ObservedAt.Equal(observed) || got.Tools == nil || *got.Tools || got.ContextLimit == nil || *got.ContextLimit != limit || got.Streaming != nil {
		t.Fatalf("lost report: %+v", got)
	}
	for name, change := range map[string]func(*contract.Scope){
		"actor":      func(q *contract.Scope) { q.ActorID = "other" },
		"cluster":    func(q *contract.Scope) { q.ClusterID = "other" },
		"binding":    func(q *contract.Scope) { q.BindingID = uuid.NewString() },
		"generation": func(q *contract.Scope) { q.Generation += "x" },
		"policy":     func(q *contract.Scope) { q.PolicyRev++ },
		"access":     func(q *contract.Scope) { q.AccessID = "" },
		"revision":   func(q *contract.Scope) { q.AccessRev++ },
		"assignment": func(q *contract.Scope) { q.AssignmentID = uuid.NewString() },
		"model":      func(q *contract.Scope) { q.Model += "x" },
		"route":      func(q *contract.Scope) { q.RouteID = uuid.NewString() },
		"credential": func(q *contract.Scope) { q.RouteRev++ },
	} {
		t.Run(name, func(t *testing.T) {
			q := scope
			change(&q)
			if _, err := s.ModelForAccess(ctx, q); !errors.Is(err, contract.ErrDispatchDenied) {
				t.Fatal(err)
			}
		})
	}
	a.Billing = contract.PersonalKey
	a, err = s.SaveModelAccess(ctx, admin, "local", a)
	must(err)
	deny(scope)
	key, err := s.SaveConnection(ctx, scope.ActorID, contract.Connection{TemplateID: template.ID, TemplateRev: template.Revision}, []byte("reader key"))
	must(err)
	_, err = s.SetDefaultModel(ctx, scope.ActorID, "local", contract.ModelDefault{
		AccessID: a.ID, AccessRev: a.Revision, RouteID: key.ID, RouteRev: key.Revision,
	})
	must(err)
	scope.AccessRev = a.Revision
	deny(scope) // The reader cannot spend against the template.
	scope.RouteID, scope.RouteRev = key.ID, key.Revision
	sparse() // Template observations belong to another credential.
	wrong := scope
	wrong.ActorID = admin.ID
	deny(wrong)
	must(s.RevokeConnection(ctx, admin.ID, true, template.ID, template.Revision))
	deny(scope)
}

func TestModelAudience(t *testing.T) {
	ctx := t.Context()
	m, pool := migrationScratchDB(t)
	if err := m.Migrate(66); err != nil {
		t.Fatal(err)
	}
	db := &DB{Pool: pool}
	s := NewAIStore(db, "local", testAIKey)
	admin := &auth.User{ID: "admin", Roles: []string{"admin"}}
	member := &auth.User{ID: "reader"}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	register := func() { t.Helper(); must(NewClusterStore(db.Pool, "").EnsureLocal(ctx, "local", "in-cluster")) }
	register()
	_, err := db.Pool.Exec(ctx, `INSERT INTO clusters(id,name,api_server_url,auth_data) VALUES('other','other','https://cluster.invalid','{}')`)
	must(err)
	connection := func(actor string, c contract.Connection) contract.Connection {
		t.Helper()
		r, e := s.SaveConnection(ctx, actor, c, []byte("test credential"))
		must(e)
		return r
	}
	template := connection(admin.ID, contract.Connection{Shared: true, Kind: "litellm", Endpoint: "https://gateway.example", AllowPersonal: true})
	create := contract.ModelAccess{RouteID: template.ID, RouteRev: template.Revision, Model: "meta/muse-glimmer-1.5", Billing: contract.SharedCredential, DataScope: contract.ModelSummaries}
	deny := func(actor, cluster, id string) {
		t.Helper()
		if _, e := s.ModelAccess(ctx, actor, cluster, id); !errors.Is(e, contract.ErrDispatchDenied) {
			t.Fatalf("model visible or leaked error to %s: %v", actor, e)
		}
	}
	if _, err := s.SaveModelAccess(ctx, member, "local", create); !errors.Is(err, contract.ErrDispatchDenied) {
		t.Fatalf("member created a share: %v", err)
	}
	choice, err := s.SaveModelAccess(ctx, admin, "local", create)
	must(err)
	if choice.OwnerID != admin.ID || choice.Revision != 1 || choice.Governed || choice.PolicyRev != 1 || choice.PolicyID == "" {
		t.Fatal("incorrect creator or governance", choice)
	}
	_, err = s.ModelAccess(ctx, admin.ID, "local", choice.ID)
	must(err)
	policy, err := s.Policies(ctx, "local")
	must(err)
	if policy.Revision != 1 || len(policy.Grants) != 0 {
		t.Fatal("created grant or missing policy")
	}
	deny(member.ID, "local", choice.ID)
	deny(admin.ID, "other", choice.ID)
	deny(admin.ID, "local", "not-a-uuid")
	deny(admin.ID, "local", uuid.NewString())
	choice.Audience = []string{member.ID}
	forged := choice
	forged.OwnerID = member.ID
	if _, err := s.SaveModelAccess(ctx, member, "local", forged); !errors.Is(err, contract.ErrDispatchDenied) {
		t.Fatal("member edited audience", err)
	}
	shared, err := s.SaveModelAccess(ctx, admin, "local", choice)
	must(err)
	if _, err := s.SaveModelAccess(ctx, admin, "local", choice); !errors.Is(err, contract.ErrConflict) {
		t.Fatal("stale share update", err)
	}
	selected := contract.ModelDefault{AccessID: shared.ID, AccessRev: shared.Revision}
	def, err := s.SetDefaultModel(ctx, member.ID, "local", selected)
	must(err)
	if _, err := s.SetDefaultModel(ctx, member.ID, "local", selected); !errors.Is(err, contract.ErrConflict) {
		t.Fatal("lost default CAS", err)
	}
	resolved, version, err := s.DefaultModel(ctx, member.ID, "local")
	must(err)
	if version != def.Revision || len(resolved.Audience) != 0 {
		t.Fatal("incorrect default version or exposed other subjects")
	}
	if resolved.RouteID != template.ID || resolved.Revision != shared.Revision || resolved.OwnerID != admin.ID || resolved.DataScope != contract.ModelSummaries {
		t.Fatal("default changed the shared choice")
	}
	if _, _, err := s.DefaultModel(ctx, admin.ID, "local"); !errors.Is(err, contract.ErrDispatchDenied) {
		t.Fatal("member overwrote admin default", err)
	}
	shared.Audience = nil
	shared, err = s.SaveModelAccess(ctx, admin, "local", shared)
	must(err)
	deny(member.ID, "local", shared.ID)
	if stale, rev, err := s.DefaultModel(ctx, member.ID, "local"); !errors.Is(err, contract.ErrDispatchDenied) || stale.ID != "" || rev != def.Revision {
		t.Fatal("default survived revocation", err)
	}
	shared.Audience = []string{member.ID}
	shared.Billing, shared.DataScope = contract.PersonalKey, contract.ModelChat
	shared, err = s.SaveModelAccess(ctx, admin, "local", shared)
	must(err)
	deny(member.ID, "local", shared.ID)
	personal := contract.Connection{TemplateID: template.ID, TemplateRev: template.Revision}
	wrong := connection("another", personal)
	def.AccessRev, def.RouteID, def.RouteRev = shared.Revision, wrong.ID, wrong.Revision
	if _, err := s.SetDefaultModel(ctx, member.ID, "local", def); !errors.Is(err, contract.ErrDispatchDenied) {
		t.Fatal("used another actor's credential", err)
	}
	key := connection(member.ID, personal)
	def.RouteID, def.RouteRev = key.ID, key.Revision
	def, err = s.SetDefaultModel(ctx, member.ID, "local", def)
	must(err)
	mine, err := s.ModelAccess(ctx, member.ID, "local", shared.ID)
	must(err)
	if mine.RouteID != key.ID || mine.TemplateID != template.ID || mine.DataScope != contract.ModelChat {
		t.Fatal("personal route altered scope or payer")
	}
	personal.ID, personal.Revision = key.ID, key.Revision
	key = connection(member.ID, personal)
	deny(member.ID, "local", shared.ID)
	def.RouteRev = key.Revision
	def, err = s.SetDefaultModel(ctx, member.ID, "local", def)
	must(err)
	_, err = s.ModelAccess(ctx, member.ID, "local", shared.ID)
	must(err)
	must(s.RevokeConnection(ctx, member.ID, false, key.ID, key.Revision))
	deny(member.ID, "local", shared.ID)
	key = connection(member.ID, contract.Connection{TemplateID: template.ID, TemplateRev: template.Revision})
	def.RouteID, def.RouteRev = key.ID, key.Revision
	_, err = s.SetDefaultModel(ctx, member.ID, "local", def)
	must(err)
	_, err = s.SetDefaultModel(ctx, admin.ID, "local", contract.ModelDefault{AccessID: shared.ID, AccessRev: shared.Revision, RouteID: key.ID, RouteRev: key.Revision})
	if !errors.Is(err, contract.ErrDispatchDenied) {
		t.Fatal("admin borrowed a user's personal key", err)
	}
	// Both billing modes work immediately before the template changes.
	direct, err := s.SaveModelAccess(ctx, admin, "local", create)
	must(err)
	_, err = s.ModelAccess(ctx, admin.ID, "local", direct.ID)
	must(err)
	_, err = s.ModelAccess(ctx, member.ID, "local", shared.ID)
	must(err)
	template = connection(admin.ID, template)
	deny(member.ID, "local", shared.ID)
	deny(admin.ID, "local", direct.ID)
	create.RouteRev = template.Revision
	other, err := s.SaveModelAccess(ctx, admin, "local", create)
	must(err)
	// Two first selections cannot both observe an absent default.
	results := make(chan error, 2)
	for range 2 {
		go func() {
			_, err := s.SetDefaultModel(ctx, admin.ID, "local", contract.ModelDefault{AccessID: other.ID, AccessRev: other.Revision})
			results <- err
		}()
	}
	a, b := <-results, <-results
	if !(a == nil && errors.Is(b, contract.ErrConflict) || b == nil && errors.Is(a, contract.ErrConflict)) {
		t.Fatal("expected one successful default", a, b)
	}
	url := withDatabase(t, migrationTestBaseURL(t), db.Pool.Config().ConnConfig.Database)
	if err := RollbackAIModelAccessMigration(ctx, url); !isPgError(err, "P0001") {
		t.Fatal("discarded choices during rollback", err)
	}
	_, err = db.Pool.Exec(ctx, `DELETE FROM clusters WHERE is_local`)
	must(err)
	register()
	deny(admin.ID, "local", other.ID)
	if _, rev, err := s.DefaultModel(ctx, admin.ID, "local"); !errors.Is(err, contract.ErrDispatchDenied) || rev != 0 {
		t.Fatal("reused a deleted registration's default", err)
	}
	if _, err := s.SaveModelAccess(ctx, admin, "local", other); err == nil {
		t.Fatal("recreated stale access after local registration replacement")
	}
}

func TestModelAccessGovernance(t *testing.T) {
	ctx := t.Context()
	m, pool := migrationScratchDB(t)
	if err := m.Migrate(66); err != nil {
		t.Fatal(err)
	}
	db := &DB{Pool: pool}
	s := NewAIStore(db, "local", testAIKey)
	admin := &auth.User{ID: "admin", Roles: []string{"admin"}}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(NewClusterStore(db.Pool, "").EnsureLocal(ctx, "local", "in-cluster"))
	conn := contract.Connection{Shared: true, Kind: "litellm", Endpoint: "https://gateway.example"}
	original, err := s.SaveConnection(ctx, admin.ID, conn, []byte("first"))
	must(err)
	choose := func(c contract.Connection) contract.ModelAccess {
		t.Helper()
		a, err := s.SaveModelAccess(ctx, admin, "local", contract.ModelAccess{RouteID: c.ID, RouteRev: c.Revision, Model: "review", Billing: contract.SharedCredential, DataScope: contract.ModelChat})
		must(err)
		return a
	}
	first := choose(original)
	policy, err := s.Policies(ctx, "local")
	must(err)
	must(s.PutPolicies(ctx, admin.ID, policy))
	got, err := s.ModelAccess(ctx, admin.ID, "local", first.ID)
	must(err)
	if !got.Governed || got.PolicyRev != 2 {
		t.Fatal("ignored live explicit policy", got)
	}
	clone, err := s.SaveConnection(ctx, admin.ID, conn, []byte("other"))
	must(err)
	if !choose(clone).Governed {
		t.Fatal("clone bypassed policy")
	}
	rotated, err := s.SaveConnection(ctx, admin.ID, original, []byte("next"))
	must(err)
	if !choose(rotated).Governed {
		t.Fatal("rotation bypassed policy")
	}
	now := time.Now()
	must(s.CreateBudget(ctx, contract.Budget{ID: uuid.NewString(), RouteID: original.ID, StartsAt: now.Add(-2 * time.Hour), EndsAt: now.Add(-time.Hour), Calls: 1, Bytes: 512, Tokens: 512}))
	rotated.Endpoint = "https://replacement.example"
	rotated, err = s.SaveConnection(ctx, admin.ID, rotated, []byte("replaced"))
	must(err)
	if !choose(clone).BudgetRequired {
		t.Fatal("moving the original route lost its spending restriction on a clone")
	}
	clone.Endpoint = "https://bridge.example"
	clone, err = s.SaveConnection(ctx, admin.ID, clone, []byte("moved"))
	must(err)
	if !choose(clone).BudgetRequired {
		t.Fatal("moving a clone lost its inherited spending restriction")
	}
	conn.Endpoint = clone.Endpoint
	second, err := s.SaveConnection(ctx, admin.ID, conn, []byte("second clone"))
	must(err)
	if !choose(second).BudgetRequired {
		t.Error("second clone bypassed the original spending restriction")
	}
	_, err = pool.Exec(ctx, `DELETE FROM ai_model_origins WHERE route_id=$1`, original.ID)
	must(err)
	if !choose(rotated).BudgetRequired {
		t.Error("route with missing origin history bypassed its own budget")
	}
	conn.Endpoint = "https://another.example"
	fresh, err := s.SaveConnection(ctx, admin.ID, conn, []byte("third"))
	must(err)
	if choose(fresh).BudgetRequired {
		t.Fatal("unrelated route inherited a route-specific budget")
	}
	must(s.CreateBudget(ctx, contract.Budget{ID: uuid.NewString(), StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour), Calls: 2, Bytes: 4096, Tokens: 4096}))
	if !choose(fresh).BudgetRequired {
		t.Fatal("new route skipped installation budget")
	}
}

func TestModelAccessPersonalLineage(t *testing.T) {
	ctx := t.Context()
	m, pool := migrationScratchDB(t)
	s := NewAIStore(&DB{Pool: pool}, "local", testAIKey)
	admin := &auth.User{ID: "admin", Roles: []string{"admin"}}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	save := func(owner string, c contract.Connection) contract.Connection {
		t.Helper()
		r, err := s.SaveConnection(ctx, owner, c, []byte("key"))
		must(err)
		return r
	}
	must(m.Migrate(65))
	a := save(admin.ID, contract.Connection{Shared: true, Kind: "litellm", Endpoint: "https://legacy.example", AllowPersonal: true})
	must(m.Migrate(66))
	must(NewClusterStore(pool, "").EnsureLocal(ctx, "local", "in-cluster"))
	b := save(admin.ID, contract.Connection{Shared: true, Kind: "litellm", Endpoint: "https://new.example", AllowPersonal: true})
	now := time.Now()
	budget := func(route string) {
		t.Helper()
		must(s.CreateBudget(ctx, contract.Budget{ID: uuid.NewString(), RouteID: route, StartsAt: now.Add(-2 * time.Hour), EndsAt: now.Add(-time.Hour), Calls: 1, Bytes: 512, Tokens: 512}))
	}
	budget(a.ID)
	choice := contract.ModelAccess{RouteID: b.ID, RouteRev: b.Revision, Model: "test", Billing: contract.SharedCredential, DataScope: contract.ModelChat, Audience: []string{"reader", "member"}}
	shared, err := s.SaveModelAccess(ctx, admin, "local", choice)
	must(err)
	choice.Billing = contract.PersonalKey
	personal, err := s.SaveModelAccess(ctx, admin, "local", choice)
	must(err)
	child := contract.Connection{TemplateID: b.ID, TemplateRev: b.Revision}
	key := save("reader", child)
	def, err := s.SetDefaultModel(ctx, "reader", "local", contract.ModelDefault{AccessID: personal.ID, AccessRev: personal.Revision, RouteID: key.ID, RouteRev: key.Revision})
	must(err)
	check := func(wantPersonalBudget bool) {
		t.Helper()
		direct, err := s.ModelAccess(ctx, "reader", "local", shared.ID)
		must(err)
		mine, err := s.ModelAccess(ctx, "reader", "local", personal.ID)
		must(err)
		if direct.Governed || direct.BudgetRequired || mine.Governed || mine.BudgetRequired != wantPersonalBudget {
			t.Errorf("reader restrictions shared=%t/%t personal=%t/%t, want only personal budget=%t", direct.Governed, direct.BudgetRequired, mine.Governed, mine.BudgetRequired, wantPersonalBudget)
		}
	}
	check(false)
	moved := save("member", contract.Connection{TemplateID: a.ID, TemplateRev: a.Revision})
	moved = save("member", contract.Connection{ID: moved.ID, Revision: moved.Revision, TemplateID: b.ID, TemplateRev: b.Revision})
	check(false)
	must(s.RevokeConnection(ctx, "member", false, moved.ID, moved.Revision))
	check(false)
	budget(key.ID)
	check(true)
	child.ID, child.Revision = key.ID, key.Revision
	key = save("reader", child)
	def.RouteRev = key.Revision
	_, err = s.SetDefaultModel(ctx, "reader", "local", def)
	must(err)
	check(true)
}

func TestModelAccessLegacyDestination(t *testing.T) {
	ctx := t.Context()
	m, pool := migrationScratchDB(t)
	s := NewAIStore(&DB{Pool: pool}, "local", testAIKey)
	admin := &auth.User{ID: "owner", Roles: []string{"admin"}}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(m.Migrate(65))
	conn := contract.Connection{Shared: true, Kind: "litellm", Endpoint: "https://gateway.example"}
	original, err := s.SaveConnection(ctx, admin.ID, conn, []byte("test"))
	must(err)
	must(m.Migrate(66))
	must(NewClusterStore(pool, "").EnsureLocal(ctx, "local", "in-cluster"))
	check := func(c contract.Connection, want bool) contract.Connection {
		t.Helper()
		r, err := s.SaveConnection(ctx, admin.ID, c, []byte("test"))
		must(err)
		a, err := s.SaveModelAccess(ctx, admin, "local", contract.ModelAccess{RouteID: r.ID, RouteRev: r.Revision, Model: "test", Billing: contract.SharedCredential, DataScope: contract.ModelChat})
		must(err)
		if a.Governed != want {
			t.Fatalf("governed=%v, want %v for %s", a.Governed, want, c.Endpoint)
		}
		return r
	}
	original.Endpoint = "https://replacement.example"
	check(original, true)
	conn.Endpoint = "https://GATEWAY.example:443/v1"
	check(conn, true)
	conn.Endpoint = "https://replacement.example/v1"
	check(conn, true)
	conn.Endpoint = "https://new.example/v1"
	peer := check(conn, false)
	bridge := check(conn, false)
	bridge.Endpoint = original.Endpoint
	check(bridge, true)
	peer.Endpoint = "https://moved.example"
	check(peer, true)
	conn.Endpoint = peer.Endpoint
	check(conn, true)
}
