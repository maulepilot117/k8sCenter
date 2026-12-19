package server

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/config"
)

type fakeClientIPProxyStore struct{ cidrs []string }

func (f *fakeClientIPProxyStore) ClientIPProxies(context.Context) ([]string, error) {
	return f.cidrs, nil
}

func (f *fakeClientIPProxyStore) SetClientIPProxies(_ context.Context, c []string) error {
	f.cidrs = c
	return nil
}

func clientIPProxyServer(preset ...string) (*Server, *fakeClientIPProxyStore, *captureAudit) {
	store := &fakeClientIPProxyStore{cidrs: []string{"10.0.5.0/24"}}
	rec := &captureAudit{}
	cfg := &config.Config{}
	cfg.Server.ClientIPProxyCIDRs = preset
	return &Server{
		Config:             cfg,
		Logger:             slog.New(slog.NewTextHandler(io.Discard, nil)),
		AuditLogger:        rec,
		ClientIPProxyStore: store,
		frontendPeer:       func(ip net.IP) bool { return ip.Equal(net.ParseIP("10.42.0.9")) },
	}, store, rec
}

func decodeProxies(t *testing.T, rr *httptest.ResponseRecorder) clientIPProxiesView {
	t.Helper()
	var resp struct {
		Data clientIPProxiesView `json:"data"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decoding %s: %v", rr.Body.String(), err)
	}
	return resp.Data
}

func TestClientIPProxies_GetShowsSavedOrPreset(t *testing.T) {
	s, _, _ := clientIPProxyServer()
	rr := httptest.NewRecorder()
	s.handleGetClientIPProxies(rr, httptest.NewRequest(http.MethodGet, "/", nil))
	if v := decodeProxies(t, rr); v.Preset || !slices.Equal(v.CIDRs, []string{"10.0.5.0/24"}) {
		t.Errorf("saved view = %+v", v)
	}

	s, _, _ = clientIPProxyServer("192.0.2.0/28")
	rr = httptest.NewRecorder()
	s.handleGetClientIPProxies(rr, httptest.NewRequest(http.MethodGet, "/", nil))
	if v := decodeProxies(t, rr); !v.Preset || !slices.Equal(v.CIDRs, []string{"192.0.2.0/28"}) {
		t.Errorf("preset view = %+v; the preset must win", v)
	}
}

func TestClientIPProxies_Save(t *testing.T) {
	put := func(s *Server, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPut, "/", strings.NewReader(body))
		req = req.WithContext(auth.ContextWithUser(req.Context(), &auth.User{Username: "admin", Roles: []string{"admin"}}))
		rr := httptest.NewRecorder()
		s.handleSaveClientIPProxies(rr, req)
		return rr
	}

	s, store, rec := clientIPProxyServer()
	if rr := put(s, `{"cidrs":[" 10.1.0.0/16 ","fd00::/64","10.1.0.0/16",""]}`); rr.Code != http.StatusOK {
		t.Fatalf("valid list = %d: %s", rr.Code, rr.Body.String())
	}
	if want := []string{"10.1.0.0/16", "fd00::/64"}; !slices.Equal(store.cidrs, want) {
		t.Errorf("saved %q; want %q, trimmed and without repeats", store.cidrs, want)
	}
	if len(rec.entries) != 1 {
		t.Errorf("audit entries = %d; want 1", len(rec.entries))
	}

	for _, body := range []string{`{"cidrs":["10.1.0.0"]}`, `{"cidrs":["0.0.0.0/0"]}`, `{"cidrs":["::/0"]}`, `not json`} {
		before := slices.Clone(store.cidrs)
		if rr := put(s, body); rr.Code != http.StatusBadRequest {
			t.Errorf("%s = %d; want 400", body, rr.Code)
		}
		if !slices.Equal(store.cidrs, before) {
			t.Errorf("%s changed the saved list", body)
		}
	}

	s, _, _ = clientIPProxyServer("192.0.2.0/28")
	if rr := put(s, `{"cidrs":["10.1.0.0/16"]}`); rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), reasonClientIPProxiesPreset) {
		t.Errorf("saving over a preset = %d %s; want 409 %s", rr.Code, rr.Body.String(), reasonClientIPProxiesPreset)
	}
}

// Only a frontend pod's own request gets the list: not another address, and
// not a browser request the frontend relays (it carries X-Real-IP).
func TestClientIPProxies_InternalAnswersOnlyTheFrontend(t *testing.T) {
	s, _, _ := clientIPProxyServer()
	get := func(peer string, header ...string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/internal/client-ip-proxies", nil)
		req.RemoteAddr = peer
		if len(header) == 2 {
			req.Header.Set(header[0], header[1])
		}
		rr := httptest.NewRecorder()
		s.handleInternalClientIPProxies(rr, req)
		return rr
	}

	rr := get("10.42.0.9:51000")
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "10.0.5.0/24") {
		t.Fatalf("frontend pod = %d %s; want the list", rr.Code, rr.Body.String())
	}
	for name, rr := range map[string]*httptest.ResponseRecorder{
		"another pod":         get("10.42.0.10:51000"),
		"relayed X-Real-IP":   get("10.42.0.9:51000", "X-Real-IP", "198.51.100.7"),
		"relayed X-Forwarded": get("10.42.0.9:51000", "X-Forwarded-For", "198.51.100.7"),
	} {
		if rr.Code != http.StatusNotFound {
			t.Errorf("%s = %d; want 404", name, rr.Code)
		}
	}
	s.frontendPeer = nil
	if rr := get("10.42.0.9:51000"); rr.Code != http.StatusNotFound {
		t.Errorf("no frontend Service configured = %d; want 404", rr.Code)
	}
}
