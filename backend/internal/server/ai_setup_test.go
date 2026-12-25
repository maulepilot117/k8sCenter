package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/store"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"
)

type setupProbeFixture struct {
	*settingsStore
	keys       *store.AIStore
	conn       contract.Connection
	consent    contract.Consent
	claim      bool
	max        contract.Usage
	saved      int64
	paid, gets int
	catalog    string
	report     *contract.ModelSnapshot
	revoke     func()
	afterSend  func()
}

func (f *setupProbeFixture) Connection(context.Context, string, string, int64) (contract.Connection, error) {
	return f.conn, nil
}
func (f *setupProbeFixture) Seal(b store.RecordBinding, v []byte) ([]byte, int, error) {
	return f.keys.Seal(b, v)
}
func (f *setupProbeFixture) Open(b store.RecordBinding, v []byte, k int) ([]byte, error) {
	return f.keys.Open(b, v, k)
}
func (f *setupProbeFixture) ClaimAIProbe(_ context.Context, id string, _ contract.Scope) (contract.Lease, error) {
	if f.claim {
		return contract.Lease{}, contract.ErrConsentRequired
	}
	f.claim = true
	return contract.Lease{JobID: id, WorkerID: "model-probe", Epoch: 1, ExpiresAt: time.Now().Add(30 * time.Second)}, nil
}
func (f *setupProbeFixture) Finish(context.Context, contract.Lease, string) error { return nil }
func (f *setupProbeFixture) SaveAIProbe(_ context.Context, _ contract.Lease, _ contract.Consent, limit int64, usage bool) error {
	if !usage {
		return errors.New("missing observed usage")
	}
	f.saved = limit
	return nil
}
func (f *setupProbeFixture) SetupCapacity(context.Context, contract.Scope) (contract.SetupCapacity, error) {
	return contract.SetupCapacity{Calls: 1, Tokens: 544, Bytes: 1024}, nil
}
func (f *setupProbeFixture) InvestigationModel(context.Context, string, int64, string) (contract.ModelSnapshot, error) {
	if f.report != nil {
		return *f.report, nil
	}
	return contract.ModelSnapshot{}, contract.ErrConnectionNotFound
}
func (f *setupProbeFixture) SaveConsent(_ context.Context, c contract.Consent) error {
	f.consent = c
	return nil
}
func (f *setupProbeFixture) LoadConsent(context.Context, string, string) (contract.Consent, error) {
	return f.consent, nil
}
func (f *setupProbeFixture) StopConsent(context.Context, string, string, string, string, string) error {
	return nil
}
func (f *setupProbeFixture) BeginDispatch(_ context.Context, _ contract.Lease, a contract.DispatchAttempt) error {
	f.max = a.Maximum
	return nil
}
func (f *setupProbeFixture) CheckDispatch(context.Context, contract.Lease, contract.DispatchAttempt) error {
	return nil
}
func (f *setupProbeFixture) EndDispatch(context.Context, contract.Lease, contract.DispatchAttempt, contract.Usage, string) error {
	return nil
}
func (f *setupProbeFixture) BindCatalog(ctx context.Context, _ string, _ contract.Connection, _ string, check func(context.Context) error) (ai.CloudBinding, error) {
	return ai.CloudBinding{Provider: f, Credential: []byte("secret-canary")}, check(ctx)
}
func (f *setupProbeFixture) BindCloud(context.Context, contract.Scope, ai.Route, ai.CloudIdentity) (ai.CloudBinding, error) {
	if f.revoke != nil {
		f.revoke()
	}
	return ai.CloudBinding{Provider: f, Credential: []byte("secret-canary")}, nil
}

func (f *setupProbeFixture) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Header.Get("X-Api-Key") != "secret-canary" || r.URL.Host != "api.anthropic.com" {
		return nil, errors.New("unexpected credential or destination")
	}
	media, body := "application/json", f.catalog
	switch r.Method {
	case http.MethodGet:
		if r.URL.Path != "/v1/models" || r.Body != nil {
			return nil, errors.New("unexpected catalog request")
		}
		f.gets++
	case http.MethodPost:
		raw, _ := io.ReadAll(r.Body)
		if r.URL.Path != "/v1/messages" || string(raw) != `{"max_tokens":32,"messages":[{"role":"user","content":"Reply with exactly OK."}],"model":"m","stream":true}` {
			return nil, errors.New("unexpected probe")
		}
		f.paid++
		if f.afterSend != nil {
			f.afterSend()
		}
		media = "text/event-stream"
		body = `data: {"type":"message_start","message":{"id":"msg","role":"assistant","usage":{"input_tokens":7,"output_tokens":1}}}

data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"OK"}}

data: {"type":"content_block_stop","index":0}

data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}

data: {"type":"message_stop"}

`
	}
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {media}}, Body: io.NopCloser(strings.NewReader(body))}, nil
}

func TestAIModelSetup(t *testing.T) {
	svc, st, clients := settingsFixture(t)
	srv, admin, user := aiAuditServer(t, svc)
	admin.KubernetesUsername = "alice"
	admin.KubernetesGroups = []string{"ops"}
	grant := &st.p.Grants[0]
	grant.Rules[0].Fields = []string{"prompt", "output", "status", "instructions"}
	f := &setupProbeFixture{settingsStore: st, keys: store.NewAIStore(nil, "local", strings.Repeat("k", 32)),
		conn:    contract.Connection{ID: templateID, Kind: "anthropic", Endpoint: "https://api.anthropic.com", Revision: 1, Shared: true, HasCredential: true},
		catalog: `{"data":[{"id":"m","max_input_tokens":200000,"max_tokens":8192}],"has_more":false}`}
	svc.Store = f
	svc.Router.Store = f
	svc.Session = func(context.Context, string, string) (*auth.User, time.Time, error) {
		user := *admin
		return &user, time.Now().Add(time.Hour), nil
	}
	body := fmt.Sprintf(`{"routeId":%q,"routeRev":1}`, templateID)
	for _, tc := range []struct {
		actor *auth.User
		body  string
		code  int
	}{{user, body, 403}, {admin, strings.Replace(body, ":1", ":2", 1), 409}, {admin, `{"routeId":"invalid","routeRev":1}`, 400}} {
		if rec := aiRequest(t, srv, tc.actor, "POST", modelsPath+"/discover", tc.body); rec.Code != tc.code {
			t.Fatalf("discover %d %s", rec.Code, rec.Body.String())
		}
	}
	f.conn.Kind, f.conn.Endpoint = "litellm", "https://gateway.example"
	if rec := aiRequest(t, srv, admin, "POST", modelsPath+"/discover", body); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"manual":true`) {
		t.Fatalf("manual %d %s", rec.Code, rec.Body.String())
	}
	f.conn.Kind, f.conn.Endpoint = "anthropic", "https://api.anthropic.com"
	req := aiVerifyModel{OperationID: uuid.NewString(), RouteID: templateID, RouteRev: 1, GrantID: grant.ID, Model: "m"}
	raw, _ := json.Marshal(req)
	if got := aiRequest(t, srv, admin, "POST", modelsPath+"/verify", strings.TrimSuffix(string(raw), "}")+`,"prompt":"custom"}`); got.Code != 400 {
		t.Fatalf("custom prompt %d", got.Code)
	}
	if got := aiRequest(t, srv, admin, "POST", modelsPath+"/verify", string(raw)); got.Code != 200 || !strings.Contains(got.Body.String(), `"confirmation"`) || strings.Contains(got.Body.String(), "uid1") {
		t.Fatalf("preview %d %s", got.Code, got.Body.String())
	}
	setup := modelSetup{svc: svc, binder: f}
	e := &contract.AuditEntry{ClusterID: "local"}
	verify := func() (modelVerification, error) { return setup.verify(t.Context(), admin, e, req) }
	synctest.Test(t, func(t *testing.T) {
		original := svc.Session
		defer func() { svc.Session = original }()
		end := time.Now().Add(time.Second)
		svc.Session = func(context.Context, string, string) (*auth.User, time.Time, error) { return admin, end, nil }
		p, err := setup.verify(t.Context(), admin, e, req)
		if err != nil || !p.ExpiresAt.Equal(end) {
			t.Fatalf("session-aware preview: %v", err)
		}
		end = end.Add(time.Hour)
		time.Sleep(2 * time.Second)
		retry := req
		retry.Confirmation = p.Confirmation
		if _, err = setup.verify(t.Context(), admin, e, retry); !errors.Is(err, contract.ErrConsentRequired) || f.claim || f.paid != 0 {
			t.Fatal("session renewal revived expired review")
		}
	})
	p, err := verify()
	if err != nil || p.Confirmation == "" || f.gets != 0 || f.claim || f.paid != 0 {
		t.Fatalf("preview %v", err)
	}
	req.Confirmation = p.Confirmation
	f.report = &contract.ModelSnapshot{RouteID: req.RouteID, RouteRev: 1, Model: "m", ContextLimit: new(int64(256))}
	if _, err = verify(); err == nil || f.claim || f.gets > 0 || f.paid > 0 {
		t.Fatal("partial operator evidence exceeded by preview")
	}
	f.report = nil
	admin.SessionID = "another-session"
	if _, err = verify(); !errors.Is(err, contract.ErrConsentRequired) || f.claim {
		t.Fatal("approval reused across sessions")
	}
	admin.SessionID = "admin-session"
	st.p.Revision++
	if _, err = verify(); err == nil || f.claim {
		t.Fatal("stale approval")
	}
	st.p.Revision--
	admin.KubernetesGroups = nil
	if _, err = verify(); err == nil || f.gets != 0 {
		t.Fatal("revoked audience")
	}
	admin.KubernetesGroups = []string{"ops"}
	good := f.catalog
	f.catalog = `{"data":[{"id":"m","max_tokens":null}],"has_more":false}`
	if _, err = verify(); err == nil || f.paid != 0 || f.saved != 0 {
		t.Fatal("unknown metadata authorized paid probe")
	}
	f.catalog = good
	f.claim = false
	req.OperationID = uuid.NewString()
	req.Confirmation = ""
	p, err = verify()
	if err != nil {
		t.Fatal(err)
	}
	req.Confirmation = p.Confirmation
	f.revoke = func() { admin.Roles = nil }
	if _, err = verify(); err == nil || f.paid != 0 || f.saved != 0 {
		t.Fatal("lost admin at send")
	}
	f.revoke = nil
	admin.Roles = []string{"admin"}
	for _, report := range []contract.ModelSnapshot{
		{RouteID: req.RouteID, RouteRev: 1, Model: "m", Streaming: new(false)},
		{RouteID: req.RouteID, RouteRev: 1, Model: "m", ContextLimit: new(int64(256))},
	} {
		f.claim = false
		req.OperationID = uuid.NewString()
		req.Confirmation = ""
		p, err = verify()
		if err != nil {
			t.Fatal(err)
		}
		req.Confirmation = p.Confirmation
		f.revoke = func() { f.report = &report }
		if _, err = verify(); err == nil || f.paid != 0 || f.saved != 0 {
			t.Fatal("operator evidence ignored at final send")
		}
		f.revoke = nil
		f.report = nil
	}
	// Invalidate the session during the last Kubernetes target read. The
	// revoked membership must be observed after the GET, even if all the
	// target UIDs and database revisions are unchanged.
	var invalidate bool
	clients.dyn.PrependReactor("get", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		if invalidate {
			admin.Roles = nil
			invalidate = false
		}
		return false, nil, nil
	})
	for _, saving := range []bool{false, true} {
		f.claim = false
		req.OperationID = uuid.NewString()
		req.Confirmation = ""
		p, err = verify()
		if err != nil {
			t.Fatal(err)
		}
		req.Confirmation = p.Confirmation
		wantCalls := 0
		if saving {
			f.afterSend = func() { invalidate = true }
			wantCalls = 1
		} else {
			f.revoke = func() { invalidate = true }
		}
		if _, err = verify(); err == nil || f.paid != wantCalls || f.saved != 0 || invalidate {
			t.Fatalf("ignored revocation after target check, saving=%v calls=%d saved=%d", saving, f.paid, f.saved)
		}
		admin.KubernetesGroups = []string{"ops"}
		admin.Roles = []string{"admin"}
		f.paid = 0
		f.afterSend = nil
		f.revoke = nil
	}
	f.report = &contract.ModelSnapshot{RouteID: req.RouteID, RouteRev: 1, Model: "m", ContextLimit: new(int64(1024))}
	f.claim = false
	req.OperationID = uuid.NewString()
	req.Confirmation = ""
	p, err = verify()
	if err != nil {
		t.Fatal(err)
	}
	req.Confirmation = p.Confirmation
	result, err := verify()
	if err != nil || !result.Verified || !f.consent.Strict || f.consent.Purpose != "probe" || f.max.Tokens() != 544 || f.max.Bytes != 1024 || f.paid != 1 || f.saved != 1024 {
		t.Fatalf("verification %v paid=%d saved=%d", err, f.paid, f.saved)
	}
	gets := f.gets
	if _, err = verify(); err == nil || f.paid != 1 || f.gets != gets {
		t.Fatal("approval replayed")
	}
}
