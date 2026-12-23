package server

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/pkg/api"
)

const aiUsagePath = "/api/v1/ai/me/usage"

type aiUsageFixture struct {
	actors  []string
	summary contract.UsageSummary
	err     error
}

func (f *aiUsageFixture) UsageSummary(_ context.Context, actor string) (contract.UsageSummary, error) {
	f.actors = append(f.actors, actor)
	return f.summary, f.err
}

func TestAIUsageBoundaries(t *testing.T) {
	svc, _ := aiFixture(t)
	srv, _, user := aiAuditServer(t, svc)
	if got := aiRequest(t, testServer(t), user, "GET", aiUsagePath, "").Code; got != 404 {
		t.Errorf("AI disabled = %d", got)
	}
	if got := aiRequest(t, srv, nil, "GET", aiUsagePath, "").Code; got != 401 {
		t.Errorf("anonymous = %d", got)
	}
	if got := aiRequest(t, srv, user, "POST", aiUsagePath, "{}").Code; got != 405 {
		t.Errorf("POST = %d", got)
	}
	rec := aiRequest(t, srv, user, "GET", aiUsagePath, "")
	if rec.Code != 503 || rec.Header().Get("Cache-Control") != "no-store" || !strings.Contains(rec.Body.String(), "ai_unavailable") {
		t.Errorf("missing usage store = %d %s", rec.Code, rec.Body)
	}
}

func TestAIUsage(t *testing.T) {
	svc, clients := aiFixture(t)
	reader := &aiUsageFixture{summary: contract.UsageSummary{
		Attempts: 3, Pending: 1, Uncertain: 1, Settled: 1,
		Bytes:               contract.UsageCount{Known: "500", Reserved: "1024"},
		InputTokens:         contract.UsageCount{Known: "12", Reserved: "35", UnknownAttempts: 2},
		OutputTokens:        contract.UsageCount{Known: "20", Reserved: "250", UnknownAttempts: 2},
		Costs:               []contract.CurrencyUsage{{Currency: "USD", Micros: contract.UsageCount{Known: "9223372036854775808", Reserved: "89", UnknownAttempts: 1}}},
		UnknownCostAttempts: 2,
	}}
	svc.Usage = reader
	srv, admin, user := aiAuditServer(t, svc)
	user.ID = "principal-id"
	for _, tc := range []struct{ query, body string }{
		{"?actorId=other", ""}, {"?clusterId=local", ""}, {"", `{"actorId":"other"}`},
	} {
		rec := aiRequest(t, srv, admin, "GET", aiUsagePath+tc.query, tc.body)
		if rec.Code != 400 || !strings.Contains(rec.Body.String(), "invalid_request") || rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("unexpected selector response = %d %s", rec.Code, rec.Body)
		}
	}
	want, err := json.Marshal(api.Response{Data: reader.summary})
	if err != nil {
		t.Fatal(err)
	}
	for _, who := range []*auth.User{user, admin} {
		rec := aiRequest(t, srv, who, "GET", aiUsagePath, "")
		if rec.Code != 200 || rec.Header().Get("Cache-Control") != "no-store" || strings.TrimSpace(rec.Body.String()) != string(want) {
			t.Fatalf("unexpected usage = %d %s", rec.Code, rec.Body)
		}
	}
	reader.err = errors.New("sensitive database failure")
	rec := aiRequest(t, srv, user, "GET", aiUsagePath, "")
	if rec.Code != 503 || rec.Header().Get("Cache-Control") != "no-store" || !strings.Contains(rec.Body.String(), "ai_unavailable") || strings.Contains(rec.Body.String(), "sensitive") || strings.Contains(rec.Body.String(), "attempts") {
		t.Errorf("failed query = %d %s", rec.Code, rec.Body)
	}
	srv.Config.AI.EncryptionKey = ""
	if got := aiRequest(t, srv, user, "GET", aiUsagePath, "").Code; got != 503 {
		t.Errorf("missing key = %d", got)
	}
	if !slices.Equal(reader.actors, []string{user.ID, admin.ID, user.ID}) || len(clients.dyn.Actions()) != 0 {
		t.Errorf("usage readers = %v, cluster requests = %d", reader.actors, len(clients.dyn.Actions()))
	}
}

func TestAIUsageAdmission(t *testing.T) {
	svc, _ := aiFixture(t)
	reader := &aiUsageFixture{}
	svc.Usage = reader
	srv, _, user := aiAuditServer(t, svc)
	synctest.Test(t, func(t *testing.T) {
		for range 60 {
			if got := aiRequest(t, srv, user, "GET", aiUsagePath, "").Code; got != 200 {
				t.Fatalf("within burst = %d", got)
			}
		}
		rec := aiRequest(t, srv, user, "GET", aiUsagePath, "")
		if rec.Code != 429 || rec.Header().Get("Cache-Control") != "no-store" || !strings.Contains(rec.Body.String(), "ai_rate_limited") || len(reader.actors) != 60 {
			t.Fatalf("over burst = %d %s, queries = %d", rec.Code, rec.Body, len(reader.actors))
		}
	})
}
