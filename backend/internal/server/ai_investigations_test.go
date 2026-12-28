package server

import (
	"github.com/kubecenter/kubecenter/internal/ai"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/config"
	"strings"
	"testing"
)

func TestAIInvestigationSelectors(t *testing.T) {
	svc, _ := aiFixture(t)
	svc.Investigations = &ai.Investigations{}
	srv, _ := changesFullServer(t, nil, nil, nil, func(d *Deps) {
		d.Config.AI = config.AIConfig{Enabled: true, EncryptionKey: strings.Repeat("k", 32)}
		d.AI = svc
	})
	user := &auth.User{ID: "user", Username: "user", Provider: "local", SessionID: "session"}
	for _, fields := range []string{
		`"accessId":"84983f3c-80ab-485e-bfd5-372801001e78","accessRev":1`,
		`"AccessID":"84983f3c-80ab-485e-bfd5-372801001e78","AccessRev":1`,
		`"accessId":""`, `"accessRev":0`,
		`"accessId":"84983f3c-80ab-485e-bfd5-372801001e78","accessRev":1,"defaultRevision":1,"grantId":"84983f3c-80ab-485e-bfd5-372801001e78"`,
	} {
		body := `{"operationId":"2b0ca306-cc9a-4934-8384-596afc2cef93","intent":"chat","message":"Hello",` + fields + `}`
		rec := aiRequest(t, srv, user, "POST", "/api/v1/ai/investigations", body)
		if rec.Code != 400 {
			t.Errorf("HTTP accepted incomplete or mixed model selectors %s at decoding: %d", fields, rec.Code)
		}
	}
}

func TestAIInvestigationRoutes(t *testing.T) {
	svc, _ := aiFixture(t)
	srv, _ := changesFullServer(t, nil, nil, nil, func(d *Deps) {
		d.Config.AI = config.AIConfig{Enabled: true, EncryptionKey: strings.Repeat("k", 32)}
		d.AI = svc
	})
	user := &auth.User{ID: "user", Username: "user", Provider: "local", SessionID: "session"}
	const path = "/api/v1/ai/investigations"
	const id = "/5db90760-5004-42eb-bba9-79a9407e57af"
	rec := aiRequest(t, srv, user, "GET", path+id+"/events?after=0", "")
	if rec.Code != 503 || rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("event stream unavailable %d", rec.Code)
	}
	for _, tc := range []struct{ verb, suffix string }{{"POST", ""}, {"POST", id + "/messages"}, {"POST", id + "/handoffs"}, {"GET", ""}, {"GET", id}, {"GET", id + "/evidence"}, {"DELETE", id}} {
		rec := aiRequest(t, srv, user, tc.verb, path+tc.suffix, "")
		if rec.Code != 503 || rec.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s %s unavailable %d", tc.verb, tc.suffix, rec.Code)
		}
	}
}
