package ai

import (
	"context"
	"crypto/sha256"
	"errors"
	"net/netip"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
)

func TestReadAdmissionPolicy(t *testing.T) {
	s, u, f, in := readFixture(t)
	in.Message = "What is a Pod?"
	i := &Investigations{svc: s, Session: s.Session}
	i.Prepare = func(Route, contract.Decision, contract.Request, contract.Usage, Model) (PreparedTransfer, error) {
		t.Fatal("provider preparation on policy failure")
		return nil, nil
	}
	f.policyErr = errors.New("private database detail")
	if id, err := i.Start(t.Context(), u, "local", in); id != "" || err != contract.ErrDispatchUnavailable {
		t.Fatalf("policy outage should be unavailable, got %q, %v", id, err)
	}
	f.policyErr = nil
	f.access.Governed = true
	if id, err := i.Start(t.Context(), u, "local", in); id != "" || err != contract.ErrDispatchDenied || f.reads != 0 {
		t.Fatalf("governed model should be denied, got %q, %v, %d credential reads", id, err, f.reads)
	}
}

func TestInteractiveOnly(t *testing.T) {
	s, u, f, in := readFixture(t)
	ctx := t.Context()
	s.Clients = nil
	f.row.Kind, f.row.TrustRef, f.row.Endpoint = "lm-studio", "internal", "https://example.com/v1"
	ip := netip.MustParseAddr("10.33.3.2")
	s.Router.Destinations.Internal = map[string]InternalService{f.row.Endpoint: {Addresses: []netip.Addr{ip}}}
	s.Router.Destinations.lookup = func(context.Context, string, string) ([]netip.Addr, error) { return []netip.Addr{ip}, nil }
	a, _ := contract.BuiltinAgent("general")
	s.Agents = &Registry{Store: &testAgentStore{agentRunStore: agentRunStore{a.ID: {a}}}, Tools: NativeTools()}
	i := &Investigations{svc: s, Session: s.Session}
	scope, err := i.launch(ctx, u, "local", uuid.NewString(), in)
	if err != nil {
		t.Fatal(err)
	}
	run, err := s.Agents.pin(ctx, scope, i.check(""), true)
	if err != nil {
		t.Fatal(err)
	}
	q := contract.Request{Scope: run.Scope(), Messages: []contract.Message{{Role: "user", Content: "What is a Pod?"}}, MaxOutputTokens: 32}
	store := &recordingDispatch{}
	d := Dispatcher{Service: s, Store: store, PreviewedAt: time.Now(), Purpose: "investigation", interactive: true,
		Maximum: contract.Usage{Bytes: 1024, BytesKnown: true, InputTokens: 1024, InputKnown: true, OutputTokens: 32, OutputKnown: true},
		Authorize: func(context.Context, contract.Request) (*auth.User, time.Time, error) {
			return u, time.Now().Add(time.Hour), nil
		},
		Prepare: func(r Route, dec contract.Decision, req contract.Request, _ contract.Usage) (PreparedTransfer, error) {
			p, ok := r.LocalGateway()
			if !ok || p.CredentialSHA256 != sha256.Sum256([]byte("test")) || p.Model != req.Scope.Model {
				t.Fatal("private credential not pinned")
			}
			b := ApprovedGateway{Router: s.Router, Policy: p}
			_, key, err := b.BindGateway(ctx, req.Scope, r, p, false)
			if err != nil || string(key) != "test" {
				t.Fatalf("private binding: %v", err)
			}
			clear(key)
			if dec.Level != 1 || !dec.Allowed || !dec.Strict || req.Scope.AgentPin != "" {
				t.Fatal("not a strict read")
			}
			return recordingTransfer{store: store, payload: [32]byte{1}}, nil
		}}
	for _, purpose := range []string{"probe", "monitor", "write", "remote", "investigation"} {
		x := d
		x.Purpose = purpose
		x.interactive = purpose != "investigation"
		if _, _, _, err := x.prepareTransfer(ctx, "", q); err == nil {
			t.Fatalf("accepted %s", purpose)
		}
	}
	for _, change := range []func(*contract.Request){
		func(v *contract.Request) { v.Tools = []contract.ToolSchema{{Name: "remote"}} },
		func(v *contract.Request) { v.EvidenceIDs = []string{"data"} },
		func(v *contract.Request) { v.ResponseSchema = []byte("{}") },
		func(v *contract.Request) { v.Scope.AgentPin = "" },
		func(v *contract.Request) { v.Scope.Intent = "write" },
		func(v *contract.Request) { v.Scope.Tools = []string{"logs"} },
		func(v *contract.Request) { v.Scope.AssignmentID = uuid.NewString() },
	} {
		bad := q
		change(&bad)
		if _, _, _, err := d.prepareTransfer(ctx, "", bad); err == nil {
			t.Fatal("malformed scope or payload accepted")
		}
	}
	if _, _, _, err := d.prepareTransfer(ctx, uuid.NewString(), q); err == nil {
		t.Fatal("grant mixed with model selection")
	}
	if f.reads != 0 {
		t.Fatal("invalid transfer read a credential")
	}
	job := uuid.NewString()
	if _, err := d.Approve(ctx, uuid.NewString(), job, "", q, [32]byte{1}); err == nil {
		t.Fatal("manual approval accepted")
	}
	d.automatic = true
	c, err := d.Approve(ctx, uuid.NewString(), job, "", q, [32]byte{1})
	if err != nil || !c.Strict || !c.Automatic || c.GrantID != "" || c.ExpiresAt.After(d.PreviewedAt.Add(15*time.Minute)) {
		t.Fatalf("automatic read approval: %v", err)
	}
	d.automatic = false
	d.ConsentID = c.ID
	lease := contract.Lease{JobID: job}
	send := func() error { _, e := d.Send(ctx, lease, q, func(contract.Delta) error { return nil }); return e }
	store.consent.Digest[0]++
	if send() == nil || store.begins != 0 {
		t.Fatal("changed digest admitted")
	}
	store.consent = c
	store.beforeWire = func() { f.access.Revision++ }
	if send() == nil || store.calls != 0 || store.begins != 1 || store.outcome != "denied" {
		t.Fatalf("revocation at transport: %+v", store)
	}
}

type localCredentialStore struct {
	*readStore
	key string
}

func (f *localCredentialStore) ConnectionCredential(context.Context, string, contract.Connection) ([]byte, error) {
	return []byte(f.key), nil
}
func (f *localCredentialStore) ModelForAccess(_ context.Context, q contract.Scope) (contract.ModelSnapshot, error) {
	return contract.ModelSnapshot{RouteID: q.RouteID, RouteRev: q.RouteRev, Model: q.Model}, nil
}

func TestPersonalLocalCredential(t *testing.T) {
	for _, kind := range []string{"lm-studio", "ollama", "vllm"} {
		for _, tc := range []struct {
			name, key, wantAuth string
			shared              bool
		}{
			{"personal anonymous", "no-auth", "", false},
			{"personal bearer", "personal-token", "bearer", false},
			{"shared anonymous", "no-auth", "none", true},
		} {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				s, u, f, in := readFixture(t)
				ctx := t.Context()
				f.row.Kind, f.row.TrustRef, f.row.Endpoint = kind, "internal", "https://example.com/v1"
				if !tc.shared {
					f.row.Shared, f.row.OwnerID = false, u.ID
					f.row.TemplateID, f.row.TemplateRev = f.row.ID, f.row.Revision
					f.row.ID = uuid.NewString()
					f.access.RouteID, f.access.Billing = f.row.ID, contract.PersonalKey
				}
				s.Router.Store = &localCredentialStore{f, tc.key}
				s.Router.Destinations.Internal = map[string]InternalService{f.row.Endpoint: {Addresses: []netip.Addr{netip.MustParseAddr("10.33.3.2")}}}
				a, _ := contract.BuiltinAgent("general")
				s.Agents = &Registry{Store: &testAgentStore{agentRunStore: agentRunStore{a.ID: {a}}}, Tools: NativeTools()}
				i := &Investigations{svc: s, Session: s.Session}
				s.Investigations = i
				calls := 0
				check := func(r Route) {
					calls++
					p, ok := r.LocalGateway()
					if !ok || p.Auth != tc.wantAuth {
						t.Errorf("unexpected gateway auth %q", p.Auth)
					}
					if tc.shared && r.localNoAuth {
						r.connection.Shared = false
						if _, ok := r.LocalGateway(); ok {
							t.Error("anonymous pin accepted as a personal route")
						}
					}
				}
				i.CheckProvider = func(_ context.Context, r Route, _ []byte, _ MetadataBinder) (*Model, error) {
					check(r)
					return nil, nil
				}
				_, err := s.CheckModel(ctx, u, f.access)
				denied := tc.wantAuth == ""
				if denied && (err != ErrModelAuth || calls != 0) || !denied && (err != nil || calls != 1) {
					t.Errorf("preflight: %v (%d provider calls)", err, calls)
				}
				scope, err := i.launch(ctx, u, "local", uuid.NewString(), in)
				if err != nil {
					t.Fatal(err)
				}
				run, err := s.Agents.pin(ctx, scope, i.check(""), true)
				if err != nil {
					t.Fatal(err)
				}
				q := contract.Request{Scope: run.Scope(), Messages: []contract.Message{{Role: "user", Content: "What is a Pod?"}}, MaxOutputTokens: 32}
				d := Dispatcher{Service: s, Store: &recordingDispatch{}, PreviewedAt: time.Now(), Purpose: "investigation", interactive: true,
					Maximum: contract.Usage{Bytes: 1024, BytesKnown: true, InputTokens: 1024, InputKnown: true, OutputTokens: 32, OutputKnown: true},
					Authorize: func(context.Context, contract.Request) (*auth.User, time.Time, error) {
						return u, time.Now().Add(time.Hour), nil
					},
					Prepare: func(r Route, _ contract.Decision, _ contract.Request, _ contract.Usage) (PreparedTransfer, error) {
						check(r)
						return recordingTransfer{payload: [32]byte{1}}, nil
					}}
				calls = 0
				_, _, _, err = d.prepareTransfer(ctx, "", q)
				if denied && (err != contract.ErrDispatchDenied || calls != 0) || !denied && (err != nil || calls != 1) {
					t.Errorf("dispatch: %v (%d provider calls)", err, calls)
				}
			})
		}
	}
}
