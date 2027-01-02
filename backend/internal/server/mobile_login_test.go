package server

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestMobileCredentialLoginRefresh(t *testing.T) {
	s := testServer(t)
	loginAdmin(t, s)
	for _, origin := range []string{"https://app.example", ""} {
		req := httptest.NewRequest("POST", "/api/v1/auth/login", strings.NewReader(`{"username":"admin","password":"password1234"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-K8sCenter-Client", "mobile")
		req.Header.Set("Origin", origin)
		w := serve(s, req)
		var out struct {
			Data struct {
				Refresh string `json:"refreshToken"`
			}
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &out) != nil {
			t.Fatalf("login status %d", w.Code)
		}
		if origin != "" {
			if out.Data.Refresh != "" || len(w.Result().Cookies()) == 0 {
				t.Fatal("browser refresh must use cookies")
			}
			continue
		}
		if out.Data.Refresh == "" || len(w.Result().Cookies()) != 0 {
			t.Fatal("mobile refresh must use body delivery")
		}
		b, _ := json.Marshal(map[string]string{"refreshToken": out.Data.Refresh})
		req = httptest.NewRequest("POST", "/api/v1/auth/refresh", strings.NewReader(string(b)))
		req.Header.Set("Content-Type", "application/json")
		rotated := serve(s, req)
		old := out.Data.Refresh
		if rotated.Code != 200 || json.Unmarshal(rotated.Body.Bytes(), &out) != nil || out.Data.Refresh == old || out.Data.Refresh == "" {
			t.Fatalf("rotation failed, status %d", rotated.Code)
		}
	}
}
