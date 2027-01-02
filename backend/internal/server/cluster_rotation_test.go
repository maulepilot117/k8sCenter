package server

import (
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kubecenter/kubecenter/internal/k8s"
	"github.com/kubecenter/kubecenter/internal/store"
)

func TestClusterRotationAdminOnly(t *testing.T) {
	s := testServer(t)
	viewer := capabilitiesIssueToken(t, s, "viewer", false)
	for _, tc := range [][2]string{{"POST", "/admin/access/targets"}, {"DELETE", "/admin/access/targets/x"}, {"PUT", "/clusters/x/credential"}, {"GET", "/clusters/x/readiness"}} {
		w := httptest.NewRecorder()
		s.Router.ServeHTTP(w, authedRequest(tc[0], "/api/v1"+tc[1], viewer, "{}"))
		if w.Code != 403 {
			t.Errorf("%v: %d want 403", tc, w.Code)
		}
	}
}

func TestClusterRotationAPI(t *testing.T) {
	db := modelChoiceDB(t)
	const key = "cluster-rotation-test-key"
	s := testServer(t)
	s.ClusterStore = store.NewClusterStore(db.Pool, key)
	s.ClusterRouter = k8s.NewClusterRouter(nil, s.ClusterStore, key, s.Logger)
	token, _ := loginAdmin(t, s)
	grantStepUp(t, s, token)
	const sensitive = "sensitive-token-never-log"
	call := func(method, path string, body any, want int) *httptest.ResponseRecorder {
		t.Helper()
		encoded, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		req := authedRequest(method, "/api/v1"+path, token, string(encoded))
		req.Header.Set("Idempotency-Key", "request1")
		w := httptest.NewRecorder()
		s.Router.ServeHTTP(w, req)
		if strings.Contains(w.Body.String(), sensitive) || strings.Contains(w.Body.String(), "BEGIN CERTIFICATE") {
			t.Fatal("credential material in response")
		}
		if w.Code != want {
			t.Fatalf("%s %s: %d want %d: %s", method, path, w.Code, want, w.Body.String())
		}
		return w
	}
	tls := httptest.NewTLSServer(http.NotFoundHandler())
	defer tls.Close()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: tls.Certificate().Raw})
	const target = "/admin/access/targets"
	body := reserveTargetInput{Name: "dev", URL: tls.URL, CA: string(ca)}
	call("POST", target, body, 400)
	body.URL = "https://203.0.113.1:6443"
	resp := call("POST", target, body, 201)
	var result struct {
		Data store.PendingTarget `json:"data"`
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &result); err != nil || result.Data.ID == "" || result.Data.Status != "pending" {
		t.Fatalf("reservation: %v", err)
	}
	retry := call("POST", target, body, 201)
	if retry.Body.String() != resp.Body.String() {
		t.Fatal("reservation changed across retry")
	}
	body.DisplayName = "changed"
	call("POST", target, body, 409)
	call("GET", "/clusters/"+result.Data.ID, nil, 404)
	call("DELETE", target+"/"+result.Data.ID, nil, 200)
	// No external traffic. A loopback origin is rejected before a request.
	c := store.ClusterRecord{ID: "rotate", Name: "rotate", APIServerURL: tls.URL, CAData: ca, AuthData: []byte("current"), AuthType: "token"}
	if err := s.ClusterStore.Create(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	before, err := s.ClusterStore.Get(t.Context(), c.ID)
	if err != nil {
		t.Fatal(err)
	}
	const rotate = "/clusters/rotate/credential"
	candidate := rotateClusterInput{Token: sensitive, CredentialRevision: 1, Generation: before.CreatedAt.Add(time.Second)}
	call("PUT", rotate, candidate, 409)
	candidate.Generation = before.CreatedAt
	call("PUT", rotate, candidate, 422)
	after, err := s.ClusterStore.Get(t.Context(), c.ID)
	if err != nil || after.CredentialRevision != 1 || string(before.AuthData) != string(after.AuthData) {
		t.Fatal("failed replacement changed credentials")
	}
	w := call("GET", "/clusters/rotate/readiness", nil, 200)
	if !strings.Contains(w.Body.String(), `"callerImpersonation":"unknown"`) {
		t.Fatal("impersonation must remain unknown")
	}
}
