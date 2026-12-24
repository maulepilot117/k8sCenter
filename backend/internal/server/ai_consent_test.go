package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
)

const (
	transferJob           = "60a5409c-e457-438e-a6f4-ef0cdae0b102"
	transferInvestigation = "adeac207-14cb-4926-affa-4a03bd64ff79"
	transferOp            = "6236e31a-8a63-486b-95c8-d2cb3684ca38"
	consentPath           = "/api/v1/ai/investigations/" + transferInvestigation + "/consents"
	stopPath              = "/api/v1/ai/investigations/" + transferInvestigation + "/stop"
	probePath             = "/api/v1/ai/connections/" + connectionID + "/probe"
	stopOp                = "9ca3f3f2-a100-4b36-b086-763182c72cc4"
	stopBody              = `{"operationId":"` + stopOp + `"}`
)

type transferFixture struct {
	ai.ConnectionStore
	connection                                       contract.Connection
	preview                                          contract.TransferPreview
	actor, session, cluster, job, operation, stopped string
	digest                                           [32]byte
	approvals, previews                              int
	err                                              error
}

func (f *transferFixture) Connection(_ context.Context, actor, id string, rev int64) (contract.Connection, error) {
	if actor != f.actor || id != connectionID || rev != 3 {
		return contract.Connection{}, errors.New("unexpected lookup")
	}
	return f.connection, nil
}

func (f *transferFixture) Preview(_ context.Context, u *auth.User, cluster, job string) (contract.TransferPreview, error) {
	f.actor, f.session, f.cluster, f.job = u.ID, u.SessionID, cluster, job
	f.previews++
	return f.preview, nil
}

func (f *transferFixture) Approve(_ context.Context, u *auth.User, p contract.TransferPreview, op string, digest [32]byte) (contract.Consent, error) {
	f.approvals++
	f.operation, f.digest = op, digest
	if u.ID != f.actor || p.JobID != f.job || len(p.Request.Messages) != 1 || p.Request.Messages[0] != f.preview.Request.Messages[0] {
		return contract.Consent{}, errors.New("unexpected approval")
	}
	return contract.Consent{ID: op, JobID: p.JobID, Scope: p.Request.Scope, Strict: true, ExpiresAt: p.Request.Scope.ExpiresAt}, f.err
}

func (f *transferFixture) Stop(_ context.Context, u *auth.User, cluster, investigation, op string) error {
	f.actor, f.session, f.cluster, f.stopped, f.operation = u.ID, u.SessionID, cluster, investigation, op
	return f.err
}

func TestAIConsentAPI(t *testing.T) {
	svc, _ := aiFixture(t)
	srv, admin, user := aiAuditServer(t, svc)
	audit := svc.Audit.(*aiAuditFixture)
	scope := contract.Scope{ActorID: user.ID, SessionID: user.SessionID, ClusterID: "local", InvestigationID: transferInvestigation,
		RouteID: connectionID, RouteRev: 3, Model: "private-canary", ExpiresAt: time.Now().Add(time.Minute)}
	p := contract.TransferPreview{JobID: transferJob, GrantID: templateID, Purpose: "investigation", PreviewedAt: time.Now(),
		Request: contract.Request{Scope: scope, Messages: []contract.Message{{Role: "user", Content: "private-canary"}}}}
	c := contract.Connection{ID: connectionID, Revision: 3, OwnerID: user.ID, HasCredential: true}
	f := &transferFixture{connection: c, preview: p}
	svc.Router = &ai.Router{Store: f}
	svc.Transfers = f
	digest := [32]byte{0xab, 0xcd, 0xef}
	body := fmt.Sprintf(`{"jobId":"%s","operationId":"%s","digest":"%x"}`, transferJob, transferOp, digest)
	check := func(u *auth.User, path, raw string, want int) string {
		t.Helper()
		rec := aiRequest(t, srv, u, "POST", path, raw)
		out := rec.Body.String()
		if rec.Code != want || strings.Contains(out, "private-canary") || strings.Contains(out, templateID) || strings.Contains(out, "session") {
			t.Fatalf("%s status %d want %d or sensitive response", path, rec.Code, want)
		}
		if want == 200 && rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("cacheable receipt")
		}
		return out
	}
	off := testServer(t)
	for _, path := range []string{consentPath, stopPath, probePath} {
		if got := aiRequest(t, off, user, "POST", path, body).Code; got != 404 {
			t.Fatalf("disabled %s = %d", path, got)
		}
		check(nil, path, body, 401)
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		tok, err := srv.TokenManager.IssueAccessToken(user)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		srv.Router.ServeHTTP(rec, req)
		if rec.Code != 403 {
			t.Fatalf("missing CSRF header %s = %d", path, rec.Code)
		}
	}
	check(user, consentPath+"?actorId=admin", body, 400)
	check(user, consentPath, body[:len(body)-1]+`,"previewedAt":"2099-01-01T00:00:00Z"}`, 400)
	check(user, strings.Replace(consentPath, transferInvestigation, "bad", 1), body, 400)
	for _, field := range []string{`"scope":{}`, `"messages":[]`, `"actorId":"admin"`, `"clusterId":"remote"`, `"jobId":null`, `"Digest":null`, `"routeId":"other"`} {
		check(user, consentPath, body[:len(body)-1]+","+field+"}", 400)
	}
	for _, raw := range []string{strings.Replace(body, transferJob, "bad", 1), strings.Replace(body, transferOp, "bad", 1),
		strings.Replace(body, `"operationId":"`+transferOp+`",`, "", 1), strings.Replace(body, "abcdef", "zz", 1), strings.Replace(body, "abcdef", "zzzzzz", 1)} {
		check(user, consentPath, raw, 400)
	}
	audit.fail = "attempt"
	check(user, consentPath, body, 503)
	audit.fail = ""
	if f.previews != 0 {
		t.Fatal("invalid or unaudited request read a preview")
	}

	check(admin, consentPath, body, 404)
	check(user, strings.Replace(consentPath, transferInvestigation, transferJob, 1), body, 404)
	check(user, probePath, body, 404)
	for _, mutate := range []func(*contract.TransferPreview){
		func(p *contract.TransferPreview) { p.JobID = transferOp },
		func(p *contract.TransferPreview) { p.Request.Scope.ActorID = "other" },
		func(p *contract.TransferPreview) { p.Request.Scope.SessionID = "other" },
		func(p *contract.TransferPreview) { p.Request.Scope.ClusterID = "other" },
	} {
		f.preview = p
		mutate(&f.preview)
		check(user, consentPath, body, 404)
	}
	f.preview = p
	f.preview.Request.Scope.ExpiresAt = time.Now().Add(-time.Minute)
	check(user, consentPath, body, 409)
	for _, previewedAt := range []time.Time{{}, time.Now().Add(time.Minute), time.Now().Add(-15 * time.Minute)} {
		f.preview = p
		f.preview.PreviewedAt = previewedAt
		check(user, consentPath, body, 409)
	}
	f.preview = p
	f.connection.OwnerID = "other"
	check(user, consentPath, body, 404)
	f.connection = c
	f.connection.Revision++
	check(user, consentPath, body, 409)
	f.connection = c
	if f.approvals != 0 {
		t.Fatal("unbound preview approved")
	}

	out := check(user, consentPath, body, 200)
	if !strings.Contains(out, transferJob) || f.approvals != 1 || f.actor != user.ID || f.session != user.SessionID || f.cluster != "local" || f.job != transferJob || f.operation != transferOp || f.digest != digest {
		t.Fatal("incorrect approval or receipt")
	}
	last := audit.events[len(audit.events)-1]
	if last.Action != "consent.approve" || last.OperationID != transferOp || last.ActorID != user.ID || last.ClusterID != "local" || last.Outcome != "success" {
		t.Fatal("missing approval audit metadata")
	}
	for _, tc := range []struct {
		err    error
		status int
	}{
		{contract.ErrConflict, 409}, {contract.ErrConsentRequired, 409}, {contract.ErrDispatchDenied, 403}, {contract.ErrBudgetExceeded, 429},
		{contract.ErrNoJob, 404}, {errors.New("private-canary"), 503},
	} {
		f.err = tc.err
		check(user, consentPath, body, tc.status)
	}
	f.err = nil
	before := f.approvals
	f.preview.Purpose = "probe"
	check(user, consentPath, body, 404)
	check(user, probePath, body, 403)
	f.preview.Request.Messages = []contract.Message{{Role: "user", Content: "Reply with exactly OK."}}
	f.preview.Request.MaxOutputTokens = 128
	check(user, strings.Replace(probePath, connectionID, templateID, 1), body, 404)
	f.preview.Request.EvidenceIDs = []string{"private-canary"}
	check(user, probePath, body, 403)
	f.preview.Request.EvidenceIDs = nil
	f.preview.Request.Tools = []contract.ToolSchema{{Name: "private-canary"}}
	check(user, probePath, body, 403)
	f.preview.Request.Tools = nil
	f.preview.Request.ResponseSchema = json.RawMessage(`{}`)
	check(user, probePath, body, 403)
	f.preview.Request.ResponseSchema = nil
	f.preview.Request.MaxOutputTokens = 129
	check(user, probePath, body, 403)
	f.preview.Request.MaxOutputTokens = 128
	f.connection.OwnerID = "other"
	check(user, probePath, body, 404)
	f.connection.Shared = true
	check(user, probePath, body, 403)
	if f.approvals != before {
		t.Fatal("unauthorized probe approved")
	}
	f.connection = c
	check(user, probePath, body, 200)
	f.preview.Request.Scope.ActorID = admin.ID
	f.preview.Request.Scope.SessionID = admin.SessionID
	check(admin, probePath, body, 404)
	f.connection.Shared = true
	check(admin, probePath, body, 200)
	if f.approvals != before+2 {
		t.Fatal("expected personal and admin probe approvals")
	}

	check(user, stopPath, body, 400)
	check(user, stopPath, "{}", 400)
	check(user, stopPath+"?cluster=other", stopBody, 400)
	if f.stopped != "" {
		t.Fatal("stop accepted overrides")
	}
	check(user, stopPath, stopBody, 200)
	if f.stopped != transferInvestigation || f.operation != stopOp || f.actor != user.ID || f.session != user.SessionID || f.cluster != "local" {
		t.Fatal("stop changed scope")
	}
	f.err = contract.ErrConflict
	if out := check(user, strings.Replace(stopPath, transferInvestigation, transferJob, 1), stopBody, 409); !strings.Contains(out, "transfer_conflict") {
		t.Fatal("missing stop operation conflict reason")
	}
	f.err = contract.ErrNoJob
	check(admin, stopPath, stopBody, 404)
	svc.Transfers = nil
	check(user, stopPath, stopBody, 503)
	check(user, consentPath, body, 503)
	raw, err := json.Marshal(audit.events)
	if err != nil || strings.Contains(string(raw), "private-canary") || strings.Contains(string(raw), templateID) || strings.Contains(string(raw), fmt.Sprintf("%x", digest)) {
		t.Fatal("sensitive audit metadata")
	}
}
