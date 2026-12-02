package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/auth/passkey"
	"github.com/kubecenter/kubecenter/internal/auth/passkey/passkeytest"
)

// fixedPasskeyList is a passkey store whose accounts all hold creds.
type fixedPasskeyList struct {
	*passkeytest.Store
	creds []auth.PasskeyCredential
}

func (f fixedPasskeyList) ListPasskeys(context.Context, string) ([]auth.PasskeyCredential, error) {
	return f.creds, nil
}

// passkeyServiceOver builds a passkey service over a store double.
func passkeyServiceOver[S interface {
	auth.PasskeyStore
	auth.EnrollmentLinkStore
}](t *testing.T, store S) *passkey.Service {
	t.Helper()
	svc, err := passkey.New(passkey.Config{RPID: loginRPID, Origins: []string{loginOrigin}, DisplayName: "k8sCenter"},
		store, auth.NewMemoryUserStore())
	if err != nil {
		t.Fatal(err)
	}
	return svc
}

// emptyStore is the in-memory store a double wraps.
func emptyStore() *passkeytest.Store { return passkeytest.NewStore(auth.NewMemoryUserStore()) }

func listMyPasskeys(srv *Server, token string) *httptest.ResponseRecorder {
	return serve(srv, authedRequest(http.MethodGet, "/api/v1/auth/me/passkeys", token, ""))
}

type passkeyList struct {
	Data     []passkeySummary `json:"data"`
	Metadata struct {
		Total int `json:"total"`
	} `json:"metadata"`
}

func decodePasskeyList(t *testing.T, w *httptest.ResponseRecorder) passkeyList {
	t.Helper()
	var out passkeyList
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &out) != nil {
		t.Fatalf("list = %d %s; want 200", w.Code, w.Body.String())
	}
	return out
}

// Covers R8/R34: each passkey shows its name, provider (from the server's
// live names, falling back to the snapshot), synced or device-bound, when it
// was added and last used, and nothing secret.
func TestListMyPasskeys_Fields(t *testing.T) {
	p := newPasskeyLogin(t, false)
	token := passkeyAccessToken(t, p)

	google := []byte{0xea, 0x9b, 0x8d, 0x66, 0x4d, 0x01, 0x1d, 0x21, 0x3c, 0xe4, 0xb6, 0xb4, 0x8c, 0xb5, 0x75, 0xd4}
	fresh := []byte{0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x88, 0x99, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff, 0x01}
	p.srv.ProviderNames.Replace(1, map[string]string{"11223344-5566-7788-99aa-bbccddeeff01": "Fresh Vault"})

	added := time.Date(2026, 11, 1, 9, 0, 0, 0, time.UTC)
	used := time.Date(2026, 11, 30, 18, 30, 0, 0, time.UTC)
	creds := []auth.PasskeyCredential{
		{ID: "pk-1", UserID: p.userID, Name: "Phone", AAGUID: google, BackupEligible: true, BackupState: true,
			CredentialID: []byte("credential-id-one-0123"), PublicKey: []byte("public-key-bytes-one"), CreatedAt: added, LastUsedAt: &used},
		{ID: "pk-2", UserID: p.userID, Name: "Desk key", AAGUID: make([]byte, 16), CreatedAt: added.Add(time.Hour)},
		{ID: "pk-3", UserID: p.userID, Name: "New vault", AAGUID: fresh, BackupEligible: true, CreatedAt: added.Add(2 * time.Hour)},
	}
	p.srv.Passkeys = passkeyServiceOver(t, fixedPasskeyList{emptyStore(), creds})

	w := listMyPasskeys(p.srv, token)
	got := decodePasskeyList(t, w)
	want := []passkeySummary{
		{ID: "pk-1", Name: "Phone", Provider: "Google Password Manager", Synced: true, CreatedAt: added, LastUsedAt: &used},
		{ID: "pk-2", Name: "Desk key", Provider: passkey.UnknownProvider, Synced: false, CreatedAt: added.Add(time.Hour)},
		{ID: "pk-3", Name: "New vault", Provider: "Fresh Vault", Synced: true, CreatedAt: added.Add(2 * time.Hour)},
	}
	if len(got.Data) != len(want) || got.Metadata.Total != len(want) {
		t.Fatalf("got %d passkeys (total %d); want %d", len(got.Data), got.Metadata.Total, len(want))
	}
	for i := range want {
		g, wnt := got.Data[i], want[i]
		if g.ID != wnt.ID || g.Name != wnt.Name || g.Provider != wnt.Provider || g.Synced != wnt.Synced ||
			!g.CreatedAt.Equal(wnt.CreatedAt) || (g.LastUsedAt == nil) != (wnt.LastUsedAt == nil) ||
			(g.LastUsedAt != nil && !g.LastUsedAt.Equal(*wnt.LastUsedAt)) {
			t.Errorf("passkey %d = %+v; want %+v", i, g, wnt)
		}
	}
	if !strings.Contains(w.Body.String(), `"lastUsedAt":null`) {
		t.Error("a never-used passkey does not report lastUsedAt as null")
	}
	if got := w.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q; want no-store", got)
	}
	body := w.Body.String()
	for _, secret := range [][]byte{creds[0].CredentialID, creds[0].PublicKey} {
		for _, enc := range []string{base64.StdEncoding.EncodeToString(secret), base64.RawURLEncoding.EncodeToString(secret)} {
			if strings.Contains(body, enc) {
				t.Errorf("the list carries key material (%s)", enc)
			}
		}
	}
}

// Without passkeys configured, and for an account that is not local, the
// list is empty, and the store is not read for a non-local account.
func TestListMyPasskeys_Empty(t *testing.T) {
	plain := testServer(t)
	token, _ := loginAdmin(t, plain)
	if got := decodePasskeyList(t, listMyPasskeys(plain, token)); len(got.Data) != 0 || got.Metadata.Total != 0 {
		t.Errorf("without passkeys configured: %+v; want an empty list", got)
	}
	if body := listMyPasskeys(plain, token).Body.String(); !strings.Contains(body, `"data":[]`) {
		t.Errorf("body = %s; want data as an empty array, not omitted", body)
	}

	p := newPasskeyLogin(t, false)
	p.srv.Passkeys = passkeyServiceOver(t, failingPasskeyList{emptyStore()})
	sid, err := auth.NewSessionID()
	if err != nil {
		t.Fatal(err)
	}
	oidc, err := p.srv.TokenManager.IssueAccessToken(&auth.User{
		ID: "oidc:idp:" + p.userID, Username: "carol", Provider: "oidc", Roles: []string{"viewer"}, SessionID: sid,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := decodePasskeyList(t, listMyPasskeys(p.srv, oidc)); len(got.Data) != 0 {
		t.Errorf("OIDC account: %+v; want an empty list", got)
	}
}

// A store that cannot be read answers 503, and the route needs a signed-in
// caller.
func TestListMyPasskeys_UnreadableAndUnauthenticated(t *testing.T) {
	p := newPasskeyLogin(t, false)
	token := passkeyAccessToken(t, p)
	p.srv.Passkeys = passkeyServiceOver(t, failingPasskeyList{emptyStore()})
	if w := listMyPasskeys(p.srv, token); w.Code != http.StatusServiceUnavailable {
		t.Errorf("unreadable store = %d %s; want 503", w.Code, w.Body.String())
	}
	w := serve(p.srv, httptest.NewRequest(http.MethodGet, "/api/v1/auth/me/passkeys", nil))
	if w.Code != http.StatusUnauthorized {
		t.Errorf("no token = %d; want 401", w.Code)
	}
}
