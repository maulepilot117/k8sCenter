package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/kubecenter/kubecenter/internal/audit"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/auth/passkey"
	"github.com/kubecenter/kubecenter/internal/auth/passkey/passkeytest"
	"github.com/kubecenter/kubecenter/internal/store"
)

// memHostname is the admin-saved passkey hostname, in memory.
type memHostname struct {
	mu sync.Mutex
	h  store.PasskeyHostname
}

func (m *memHostname) PasskeyHostname(context.Context) (store.PasskeyHostname, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.h, nil
}

func (m *memHostname) SetPasskeyHostname(_ context.Context, h store.PasskeyHostname) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.h = h
	return nil
}

type hostnameSettings struct {
	srv      *Server
	admin    string
	audit    *recordingAuditLogger
	accounts *fakePasskeyAccounts
	saved    *memHostname
}

// newHostnameSettings is an install with no passkey hostname preset or
// saved, its admin signed in with a step-up window.
func newHostnameSettings(t *testing.T) *hostnameSettings {
	t.Helper()
	srv := testServer(t)
	saved := &memHostname{}
	pkStore := emptyStore()
	srv.Passkeys = passkey.NewWithHostnames(passkey.NewHostnames(passkey.Config{DisplayName: "k8sCenter"}, saved), pkStore, pkStore.Users())
	accounts := &fakePasskeyAccounts{inv: auth.PasskeyInventory{CredentialsByRPID: map[string]int{}}}
	srv.PasskeyAccounts = accounts
	rec := &recordingAuditLogger{}
	srv.AuditLogger = rec
	token, _ := loginAdmin(t, srv)
	grantStepUp(t, srv, token)
	return &hostnameSettings{srv: srv, admin: token, audit: rec, accounts: accounts, saved: saved}
}

func (h *hostnameSettings) view(t *testing.T) passkeyHostnameView {
	t.Helper()
	w := serve(h.srv, authedRequest(http.MethodGet, "/api/v1/settings/passkeys", h.admin, ""))
	var resp struct {
		Data passkeyHostnameView `json:"data"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &resp) != nil {
		t.Fatalf("GET /settings/passkeys = %d %s; want 200", w.Code, w.Body.String())
	}
	return resp.Data
}

func (h *hostnameSettings) save(body string) *httptest.ResponseRecorder {
	return serve(h.srv, authedRequest(http.MethodPut, "/api/v1/settings/passkeys", h.admin, body))
}

const exampleHostname = `{"rpId":"k8s.example.com","origins":["https://k8s.example.com"]}`

// An install starts with passkeys on and no hostname; the admin saves one,
// it is in force at once, and the change is audited.
func TestPasskeyHostname_Save(t *testing.T) {
	h := newHostnameSettings(t)
	if v := h.view(t); v.Configured || v.Preset || v.RPID != "" || v.Origins == nil {
		t.Errorf("before saving = %+v; want not configured, not preset, origins []", v)
	}

	w := h.save(exampleHostname)
	if w.Code != http.StatusOK {
		t.Fatalf("save = %d %s; want 200", w.Code, w.Body.String())
	}
	v := h.view(t)
	if !v.Configured || v.RPID != "k8s.example.com" || len(v.Origins) != 1 || v.Origins[0] != "https://k8s.example.com" {
		t.Errorf("after saving = %+v; want k8s.example.com in force", v)
	}
	if on, err := h.srv.passkeysOn(t.Context()); !on || err != nil {
		t.Errorf("passkeysOn after saving = %v, %v; want true", on, err)
	}
	if got := h.saved.h.RPID; got != "k8s.example.com" {
		t.Errorf("stored hostname = %q; want it saved", got)
	}
	var detail string
	for _, e := range h.audit.snapshot() {
		if e.Action == audit.ActionUpdate && e.ResourceKind == "Settings" {
			detail = e.Detail
		}
	}
	if !strings.Contains(detail, `passkey hostname set to "k8s.example.com"`) {
		t.Errorf("audit detail = %q; want the new hostname", detail)
	}
}

// What a browser would refuse is refused with the reason, and nothing is
// saved.
func TestPasskeyHostname_RefusesWhatBrowsersRefuse(t *testing.T) {
	h := newHostnameSettings(t)
	for name, tc := range map[string]struct{ body, want string }{
		"IP address":    {`{"rpId":"10.0.0.5","origins":["https://10.0.0.5"]}`, "IP address"},
		"plain http":    {`{"rpId":"k8s.example.com","origins":["http://k8s.example.com"]}`, "https"},
		"other host":    {`{"rpId":"k8s.example.com","origins":["https://other.example.org"]}`, "is not on hostname"},
		"no origins":    {`{"rpId":"k8s.example.com","origins":[]}`, "origins is empty"},
		"empty":         {`{"rpId":"","origins":[]}`, "empty"},
		"not JSON":      {`{`, "invalid request body"},
		"with a scheme": {`{"rpId":"https://k8s.example.com","origins":["https://k8s.example.com"]}`, "bare hostname"},
	} {
		w := h.save(tc.body)
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), tc.want) {
			t.Errorf("%s = %d %s; want 400 mentioning %q", name, w.Code, w.Body.String(), tc.want)
		}
	}
	if v := h.view(t); v.Configured {
		t.Errorf("after refused saves = %+v; want nothing saved", v)
	}
}

// A change that would stop registered passkeys working is refused until
// confirmed, and the audit entry says how many stopped.
func TestPasskeyHostname_StrandingNeedsConfirmation(t *testing.T) {
	h := newHostnameSettings(t)
	h.accounts.inv = auth.PasskeyInventory{CredentialsByRPID: map[string]int{"old.example.com": 2, "k8s.example.com": 1}}

	w := h.save(exampleHostname)
	var resp struct {
		Error struct {
			Reason string         `json:"reason"`
			Extra  map[string]any `json:"extra"`
		} `json:"error"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if w.Code != http.StatusConflict || resp.Error.Reason != reasonPasskeysWouldStrand || resp.Error.Extra["passkeys"] != float64(2) {
		t.Fatalf("unconfirmed stranding save = %d %s; want 409 %s for 2 passkeys", w.Code, w.Body.String(), reasonPasskeysWouldStrand)
	}
	if v := h.view(t); v.Configured {
		t.Errorf("after the refusal = %+v; want nothing saved", v)
	}

	if w := h.save(`{"rpId":"k8s.example.com","origins":["https://k8s.example.com"],"confirmStrand":true}`); w.Code != http.StatusOK {
		t.Fatalf("confirmed save = %d %s; want 200", w.Code, w.Body.String())
	}
	found := false
	for _, e := range h.audit.snapshot() {
		found = found || strings.Contains(e.Detail, "2 passkey(s) bound to old.example.com stop working")
	}
	if !found {
		t.Errorf("audit = %+v; want the stranded passkeys named", h.audit.snapshot())
	}

	h.accounts.invErr = errors.New("database down")
	if w := h.save(exampleHostname); w.Code != http.StatusServiceUnavailable {
		t.Errorf("save with the passkeys unreadable = %d %s; want 503", w.Code, w.Body.String())
	}
}

// A preset hostname is shown, read-only; changing the hostname needs a
// step-up window and an admin.
func TestPasskeyHostname_PresetAndGuards(t *testing.T) {
	h := newHostnameSettings(t)
	preset := passkeysBoundTo("k8s.example.com", []string{"https://k8s.example.com"}, emptyStore())
	h.srv.Passkeys = preset
	if v := h.view(t); !v.Preset || !v.Configured || v.RPID != "k8s.example.com" {
		t.Errorf("preset view = %+v; want k8s.example.com, preset", v)
	}
	w := h.save(`{"rpId":"other.example.com","origins":["https://other.example.com"]}`)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), reasonPasskeyHostnamePreset) {
		t.Errorf("save over a preset = %d %s; want 409 %s", w.Code, w.Body.String(), reasonPasskeyHostnamePreset)
	}

	h.srv.Passkeys = passkeysUnreadable(emptyStore())
	if w := serve(h.srv, authedRequest(http.MethodGet, "/api/v1/settings/passkeys", h.admin, "")); w.Code != http.StatusServiceUnavailable {
		t.Errorf("GET with the hostname unreadable = %d; want 503", w.Code)
	}
	h.srv.Passkeys = preset

	serve(h.srv, authedRequest(http.MethodDelete, "/api/v1/auth/stepup", h.admin, ""))
	assertStepUpRequired(t, h.save(exampleHostname), auth.StepUpMethodPassword)

	if _, err := h.srv.LocalAuth.CreateUser(t.Context(), "viewer", "password1234", []string{"viewer"}, nil); err != nil {
		t.Fatal(err)
	}
	viewer := signInAs(t, h.srv, "viewer", "password1234")
	if w := serve(h.srv, authedRequest(http.MethodGet, "/api/v1/settings/passkeys", viewer, "")); w.Code != http.StatusForbidden {
		t.Errorf("viewer GET = %d; want 403", w.Code)
	}
}

// Every passkey ceremony answers 409 passkeys_not_configured until a
// hostname is in force, and 503 while it cannot be read; adding a passkey
// says so before asking for a step-up.
func TestPasskeyCeremonies_NeedAHostname(t *testing.T) {
	p := newPasskeyLogin(t, false)
	token := passkeyAccessToken(t, p)
	bound := p.srv.Passkeys

	ceremonies := func() map[string]*httptest.ResponseRecorder {
		return map[string]*httptest.ResponseRecorder{
			"sign-in":      p.post("/login/begin", []byte(`{}`), nil),
			"enrollment":   p.post("/enroll/begin", []byte(`{"token":"x"}`), nil),
			"setup":        p.post("/setup/begin", []byte(`{}`), nil),
			"add":          serve(p.srv, authedRequest(http.MethodPost, "/api/v1/auth/me/passkeys/begin", token, `{}`)),
			"accepted":     serve(p.srv, authedRequest(http.MethodGet, "/api/v1/auth/me/passkeys/accepted", token, "")),
			"step-up":      serve(p.srv, authedRequest(http.MethodPost, "/api/v1/auth/stepup/passkey/begin", token, `{}`)),
			"step-up done": serve(p.srv, authedRequest(http.MethodPost, "/api/v1/auth/stepup/passkey/finish", token, `{}`)),
		}
	}

	p.srv.Passkeys = passkeysBoundTo("", nil, emptyStore())
	for name, w := range ceremonies() {
		if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), reasonPasskeysNotConfigured) {
			t.Errorf("%s before a hostname is saved = %d %s; want 409 %s", name, w.Code, w.Body.String(), reasonPasskeysNotConfigured)
		}
	}
	p.srv.Passkeys = passkeysUnreadable(emptyStore())
	for name, w := range ceremonies() {
		if w.Code != http.StatusServiceUnavailable {
			t.Errorf("%s with the hostname unreadable = %d %s; want 503", name, w.Code, w.Body.String())
		}
	}

	// Listing your own passkeys does not need a hostname.
	p.srv.Passkeys = passkeysBoundTo("", nil, emptyStore())
	if w := listMyPasskeys(p.srv, token); w.Code != http.StatusOK {
		t.Errorf("listing passkeys before a hostname is saved = %d %s; want 200", w.Code, w.Body.String())
	}
	p.srv.Passkeys = bound
	if w := p.post("/login/begin", []byte(`{}`), nil); w.Code != http.StatusOK {
		t.Errorf("sign-in with a hostname in force = %d %s; want 200", w.Code, w.Body.String())
	}
}

// A hostname the browser would refuse answers 400 before the stranding
// check, so a typo never asks the admin to confirm stranding passkeys.
func TestPasskeyHostname_ValidatesBeforeStrandCheck(t *testing.T) {
	h := newHostnameSettings(t)
	h.accounts.inv = auth.PasskeyInventory{CredentialsByRPID: map[string]int{"old.example.com": 2}}
	if w := h.save(`{"rpId":"10.0.0.5","origins":["https://10.0.0.5"]}`); w.Code != http.StatusBadRequest {
		t.Errorf("invalid hostname with passkeys stored = %d %s; want 400", w.Code, w.Body.String())
	}
}

// With a hostname in force, only the passkeys bound to it are newly
// stranded: passkeys an earlier change already stranded do not ask again,
// so editing the origins of the same hostname saves without confirming.
func TestPasskeyHostname_StrandCountsOnlyTheHostnameInForce(t *testing.T) {
	h := newHostnameSettings(t)
	h.accounts.inv = auth.PasskeyInventory{CredentialsByRPID: map[string]int{"old.example.com": 2, "k8s.example.com": 1}}
	if w := h.save(`{"rpId":"k8s.example.com","origins":["https://k8s.example.com"],"confirmStrand":true}`); w.Code != http.StatusOK {
		t.Fatalf("first save = %d %s; want 200", w.Code, w.Body.String())
	}

	sameHost := `{"rpId":"k8s.example.com","origins":["https://k8s.example.com","https://alt.k8s.example.com"]}`
	if w := h.save(sameHost); w.Code != http.StatusOK {
		t.Errorf("origins-only save = %d %s; want 200 without confirming", w.Code, w.Body.String())
	}

	w := h.save(`{"rpId":"new.example.com","origins":["https://new.example.com"]}`)
	var resp struct {
		Error struct {
			Reason string         `json:"reason"`
			Extra  map[string]any `json:"extra"`
		} `json:"error"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	rpIDs, _ := resp.Error.Extra["rpIds"].([]any)
	if w.Code != http.StatusConflict || resp.Error.Extra["passkeys"] != float64(1) || len(rpIDs) != 1 || rpIDs[0] != "k8s.example.com" {
		t.Errorf("moving off the hostname in force = %d %s; want 409 for the 1 passkey on k8s.example.com", w.Code, w.Body.String())
	}
}

// The stranding 409 says when the admin's own passkeys stop working, and
// not when they hold one on the new hostname too.
func TestPasskeyHostname_StrandSaysWhenItIncludesYou(t *testing.T) {
	h := newHostnameSettings(t)
	if w := h.save(exampleHostname); w.Code != http.StatusOK {
		t.Fatalf("first save = %d %s; want 200", w.Code, w.Body.String())
	}
	admin, err := h.srv.LocalAuth.Store().GetByUsername(t.Context(), "admin")
	if err != nil {
		t.Fatal(err)
	}
	pkStore := passkeytest.NewStore(nil)
	h.srv.Passkeys = passkey.NewWithHostnames(passkey.NewHostnames(passkey.Config{DisplayName: "k8sCenter"}, h.saved), pkStore, pkStore.Users())
	if _, _, err := pkStore.AddPasskey(t.Context(), auth.PasskeyCredential{UserID: admin.ID, CredentialID: []byte("old"), RPID: "k8s.example.com"}); err != nil {
		t.Fatal(err)
	}
	h.accounts.inv = auth.PasskeyInventory{CredentialsByRPID: map[string]int{"k8s.example.com": 1}}

	move := `{"rpId":"new.example.com","origins":["https://new.example.com"]}`
	includesYou := func() (any, string) {
		w := h.save(move)
		var resp struct {
			Error struct {
				Message string         `json:"message"`
				Extra   map[string]any `json:"extra"`
			} `json:"error"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &resp)
		if w.Code != http.StatusConflict {
			t.Fatalf("stranding save = %d %s; want 409", w.Code, w.Body.String())
		}
		return resp.Error.Extra["includesYou"], resp.Error.Message
	}
	if got, msg := includesYou(); got != true || !strings.Contains(msg, "recover-admin") {
		t.Errorf("includesYou = %v, message %q; want true and the way back named", got, msg)
	}

	if _, _, err := pkStore.AddPasskey(t.Context(), auth.PasskeyCredential{UserID: admin.ID, CredentialID: []byte("new"), RPID: "new.example.com"}); err != nil {
		t.Fatal(err)
	}
	if got, _ := includesYou(); got != false {
		t.Errorf("includesYou with a passkey on the new hostname = %v; want false", got)
	}
}

// A saved hostname edited into something browsers refuse is shown with the
// reason instead of a 503, so an admin corrects it here; it is never in
// force meanwhile.
func TestPasskeyHostname_InvalidSavedHostnameCanBeCorrected(t *testing.T) {
	h := newHostnameSettings(t)
	h.saved.h = store.PasskeyHostname{RPID: "10.0.0.5", Origins: []string{"https://10.0.0.5"}}
	v := h.view(t)
	if v.Configured || v.Invalid == "" || v.RPID != "10.0.0.5" {
		t.Errorf("invalid saved hostname view = %+v; want it shown, not configured, with the reason", v)
	}
	if w := h.save(exampleHostname); w.Code != http.StatusOK {
		t.Fatalf("correcting it = %d %s; want 200", w.Code, w.Body.String())
	}
	if v := h.view(t); !v.Configured || v.Invalid != "" || v.RPID != "k8s.example.com" {
		t.Errorf("after the correction = %+v; want k8s.example.com in force", v)
	}
}

// An invalid saved hostname is in force nowhere, so correcting it strands
// every passkey not bound to the new hostname, the ones bound to the
// invalid hostname included, as before any hostname was saved.
func TestPasskeyHostname_CorrectingInvalidHostnameCountsEveryOtherPasskey(t *testing.T) {
	h := newHostnameSettings(t)
	h.saved.h = store.PasskeyHostname{RPID: "10.0.0.5", Origins: []string{"https://10.0.0.5"}}
	h.accounts.inv = auth.PasskeyInventory{CredentialsByRPID: map[string]int{"old.example.com": 2, "10.0.0.5": 1, "k8s.example.com": 1}}

	w := h.save(exampleHostname)
	var resp struct {
		Error struct {
			Reason string         `json:"reason"`
			Extra  map[string]any `json:"extra"`
		} `json:"error"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if w.Code != http.StatusConflict || resp.Error.Reason != reasonPasskeysWouldStrand || resp.Error.Extra["passkeys"] != float64(3) {
		t.Fatalf("correcting with passkeys stored = %d %s; want 409 %s for 3 passkeys", w.Code, w.Body.String(), reasonPasskeysWouldStrand)
	}
	if got := h.saved.h.RPID; got != "10.0.0.5" {
		t.Errorf("stored hostname = %q; want the invalid one kept until confirmed", got)
	}
	if w := h.save(`{"rpId":"k8s.example.com","origins":["https://k8s.example.com"],"confirmStrand":true}`); w.Code != http.StatusOK {
		t.Fatalf("confirmed correction = %d %s; want 200", w.Code, w.Body.String())
	}
	if v := h.view(t); !v.Configured || v.Invalid != "" || v.RPID != "k8s.example.com" {
		t.Errorf("after the correction = %+v; want k8s.example.com in force", v)
	}
}

// flakyHostname is a saved hostname whose reads start failing once fail
// is set and ok reads have been used up.
type flakyHostname struct {
	memHostname
	fail  bool
	ok    int
	reads int
}

func (f *flakyHostname) PasskeyHostname(ctx context.Context) (store.PasskeyHostname, error) {
	f.mu.Lock()
	f.reads++
	failing := f.fail && f.ok == 0
	if f.fail && f.ok > 0 {
		f.ok--
	}
	f.mu.Unlock()
	if failing {
		return store.PasskeyHostname{}, errors.New("database down")
	}
	return f.memHostname.PasskeyHostname(ctx)
}

// When the hostname reads as invalid and the second read, for the stored
// values to show, fails, Settings answers 503 rather than a view without
// them.
func TestPasskeyHostname_InvalidHostnameUnreadableOnSecondRead(t *testing.T) {
	h := newHostnameSettings(t)
	flaky := &flakyHostname{memHostname: memHostname{h: store.PasskeyHostname{RPID: "10.0.0.5", Origins: []string{"https://10.0.0.5"}}}}
	pkStore := emptyStore()
	h.srv.Passkeys = passkey.NewWithHostnames(passkey.NewHostnames(passkey.Config{DisplayName: "k8sCenter"}, flaky), pkStore, pkStore.Users())

	flaky.mu.Lock()
	flaky.fail, flaky.ok, flaky.reads = true, 1, 0
	flaky.mu.Unlock()
	w := serve(h.srv, authedRequest(http.MethodGet, "/api/v1/settings/passkeys", h.admin, ""))
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("GET with the stored values unreadable = %d %s; want 503", w.Code, w.Body.String())
	}
	if flaky.reads != 2 {
		t.Errorf("hostname reads = %d; want 2 (the invalid row, then the failed read of its values)", flaky.reads)
	}
}

// A save that needs both confirmations asks about the page's address
// first and the stranded passkeys second, and saves only with both.
func TestPasskeyHostname_OriginConfirmComesBeforeStrandConfirm(t *testing.T) {
	h := newHostnameSettings(t)
	h.accounts.inv = auth.PasskeyInventory{CredentialsByRPID: map[string]int{"old.example.com": 2}}
	base := `{"rpId":"k8s.example.com","origins":["https://k8s.example.com"],"pageOrigin":"http://10.0.0.5:30080"`
	reason := func(w *httptest.ResponseRecorder) string {
		var resp struct {
			Error struct {
				Reason string `json:"reason"`
			} `json:"error"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &resp)
		return resp.Error.Reason
	}

	for name, tc := range map[string]struct {
		extra string
		want  string
	}{
		"neither":           {``, reasonPasskeyOriginUnlisted},
		"strand confirmed":  {`,"confirmStrand":true`, reasonPasskeyOriginUnlisted},
		"address confirmed": {`,"confirmOrigin":true`, reasonPasskeysWouldStrand},
	} {
		w := h.save(base + tc.extra + `}`)
		if w.Code != http.StatusConflict || reason(w) != tc.want {
			t.Errorf("%s = %d %s; want 409 %s", name, w.Code, w.Body.String(), tc.want)
		}
	}
	if v := h.view(t); v.Configured {
		t.Errorf("after the refusals = %+v; want nothing saved", v)
	}
	if w := h.save(base + `,"confirmOrigin":true,"confirmStrand":true}`); w.Code != http.StatusOK {
		t.Fatalf("both confirmed = %d %s; want 200", w.Code, w.Body.String())
	}
	if v := h.view(t); !v.Configured || v.RPID != "k8s.example.com" {
		t.Errorf("after saving = %+v; want k8s.example.com in force", v)
	}
}

// A local admin who has not confirmed their identity yet can still correct
// an invalid saved hostname: no passkey can verify against it, so step-up
// offers the password, as with no hostname saved.
func TestPasskeyHostname_InvalidSavedHostnameCorrectedAfterPasswordStepUp(t *testing.T) {
	srv := testServer(t)
	saved := &memHostname{h: store.PasskeyHostname{RPID: "10.0.0.5", Origins: []string{"https://10.0.0.5"}}}
	pkStore := emptyStore()
	srv.Passkeys = passkey.NewWithHostnames(passkey.NewHostnames(passkey.Config{DisplayName: "k8sCenter"}, saved), pkStore, pkStore.Users())
	srv.PasskeyAccounts = &fakePasskeyAccounts{inv: auth.PasskeyInventory{CredentialsByRPID: map[string]int{}}}
	token, _ := loginAdmin(t, srv)
	save := func() *httptest.ResponseRecorder {
		return serve(srv, authedRequest(http.MethodPut, "/api/v1/settings/passkeys", token, exampleHostname))
	}

	w := save()
	var refused stepUpError
	if w.Code != http.StatusPreconditionRequired || json.Unmarshal(w.Body.Bytes(), &refused) != nil ||
		len(refused.Error.Extra.Methods) != 1 || refused.Error.Extra.Methods[0] != auth.StepUpMethodPassword {
		t.Fatalf("saving without a step-up = %d %s; want 428 offering the password", w.Code, w.Body.String())
	}
	if w := postStepUpPassword(srv, token, `{"password":"password1234"}`); w.Code != http.StatusOK {
		t.Fatalf("password step-up = %d %s; want 200", w.Code, w.Body.String())
	}
	if w := save(); w.Code != http.StatusOK {
		t.Fatalf("correcting it = %d %s; want 200", w.Code, w.Body.String())
	}
	if got := saved.h.RPID; got != "k8s.example.com" {
		t.Errorf("stored hostname = %q; want the correction saved", got)
	}
}

// Saving origins that leave out the address the admin is on asks first:
// passkeys would not work there.
func TestPasskeyHostname_UnlistedPageOriginNeedsConfirmation(t *testing.T) {
	h := newHostnameSettings(t)
	elsewhere := `{"rpId":"k8s.example.com","origins":["https://k8s.example.com"],"pageOrigin":"http://10.0.0.5:30080"`
	w := h.save(elsewhere + `}`)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), reasonPasskeyOriginUnlisted) {
		t.Fatalf("unlisted page origin = %d %s; want 409 %s", w.Code, w.Body.String(), reasonPasskeyOriginUnlisted)
	}
	if v := h.view(t); v.Configured {
		t.Errorf("after the refusal = %+v; want nothing saved", v)
	}
	if w := h.save(elsewhere + `,"confirmOrigin":true}`); w.Code != http.StatusOK {
		t.Errorf("confirmed = %d %s; want 200", w.Code, w.Body.String())
	}
	listed := `{"rpId":"k8s.example.com","origins":["https://k8s.example.com"],"pageOrigin":"https://k8s.example.com"}`
	if w := h.save(listed); w.Code != http.StatusOK {
		t.Errorf("page origin listed = %d %s; want 200 without confirming", w.Code, w.Body.String())
	}
}
