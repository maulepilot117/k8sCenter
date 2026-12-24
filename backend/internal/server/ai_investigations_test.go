package server

import (
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/config"
	"strings"
	"testing"
)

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
