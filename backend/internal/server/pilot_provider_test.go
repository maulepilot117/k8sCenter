package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/access"
	"github.com/kubecenter/kubecenter/internal/auth"
	"github.com/kubecenter/kubecenter/internal/store"
)

// Exercise verified provider sign-ins through the HTTP handlers and the
// durable session-to-principal link. All directory and IdP traffic is local.
// modelChoiceDB creates and drops an isolated PostgreSQL database.
func TestPilotProviderDirectoryAccess(t *testing.T) {
	for _, provider := range []string{"oidc", "ldap"} {
		t.Run(provider, func(t *testing.T) {
			ctx := t.Context()
			db := modelChoiceDB(t)
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			s, idp, _ := oidcStepUpServer(t)
			policy := store.NewAccessStore(db.Pool)
			s.Pilot = &ManagedAccess{Policy: policy}
			must(policy.ConfigurePilot(ctx, true))
			_, err := db.Pool.Exec(ctx, `INSERT INTO local_users(id,username,password_phc,k8s_username,k8s_groups,roles)
                VALUES ('operator','operator','fixture','operator','{}','{admin}')`)
			must(err)
			must(store.NewClusterStore(db.Pool, "").EnsureLocal(ctx, "hub", "in-cluster"))
			target := access.Target{ID: "hub", Generation: "local", Marker: "marker"}
			slot := access.Entry{TargetID: "hub", Generation: "local", Role: "kc-reader", RoleUID: "role", RulesDigest: "digest", Namespace: "blue", NamespaceUID: "blue-id", BindingName: "kc-reader", BindingUID: "binding", Approved: true}
			must(policy.StageShadowCatalog(ctx, "operator", target, []access.Entry{slot}))
			snapshot := func() access.Snapshot {
				t.Helper()
				snap, err := policy.ShadowSnapshot(ctx)
				must(err)
				return snap
			}

			var directory *pilotDirectory
			group, retained := "editors", "observers"
			if provider == "ldap" {
				directory = newPilotDirectory(t)
				s.AuthRegistry.RegisterCredential("directory", "Test Directory", auth.NewLDAPProvider(directory.config, s.Logger))
				// Same display CN, distinct membership evidence.
				group, retained = "cn=ops,ou=blue,dc=test", "cn=ops,ou=green,dc=test"
			}

			type session struct {
				user    *auth.User
				refresh *http.Cookie
			}
			readSession := func(w *httptest.ResponseRecorder) session {
				t.Helper()
				var token string
				var refresh *http.Cookie
				for _, c := range w.Result().Cookies() {
					switch c.Name {
					case "oidc_access_token":
						token = c.Value
					case "refresh_token":
						refresh = c
					}
				}
				if w.Code == http.StatusOK {
					var reply struct{ Data struct{ AccessToken string } }
					must(json.Unmarshal(w.Body.Bytes(), &reply))
					token = reply.Data.AccessToken
				}
				if token == "" || refresh == nil {
					t.Fatalf("missing session credentials, status %d", w.Code)
				}
				claims, err := s.TokenManager.ValidateAccessToken(token)
				must(err)
				return session{auth.UserFromClaims(claims), refresh}
			}
			signIn := func(name, subject string, groups []string) session {
				t.Helper()
				if provider == "ldap" {
					directory.record.Store(&pilotLDAPRecord{name, subject, groups})
					body, err := json.Marshal(map[string]string{"username": name, "provider": "directory", "password": directory.password})
					must(err)
					r := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(string(body)))
					r.Header.Set("X-Requested-With", "XMLHttpRequest")
					r.Header.Set("Content-Type", "application/json")
					return readSession(serve(s, r))
				}
				idp.SetClaims(map[string]any{"sub": subject, "preferred_username": name, "email": name + "@example.test", "email_verified": true, "groups": groups})
				// Begin the provider flow directly so only callbacks consume the
				// shared five-per-minute HTTP sign-in budget in this fixture.
				oidc, ok := s.AuthRegistry.GetOIDC("corp")
				if !ok {
					t.Fatal("missing test OIDC provider")
				}
				location, err := oidc.LoginRedirect()
				must(err)
				code, state := idp.Authorize(t, location)
				return readSession(oidcCallback(s, codeQuery(code, state), nil))
			}
			refresh := func(st session) *httptest.ResponseRecorder {
				r := httptest.NewRequest(http.MethodPost, "/api/v1/auth/refresh", nil)
				r.Header.Set("X-Requested-With", "XMLHttpRequest")
				r.AddCookie(st.refresh)
				return serve(s, r)
			}
			principal := func(st session) string {
				t.Helper()
				id, admin, _, err := policy.AccessPrincipal(ctx, st.user)
				must(err)
				if admin || st.user.Provider != provider || id == "" {
					t.Fatal("unexpected session authority")
				}
				return id
			}
			checkSources := func(st session, direct, viaGroup int) {
				t.Helper()
				id, _, at, err := policy.AccessPrincipal(ctx, st.user)
				must(err)
				for _, src := range access.ResolveShadow(snapshot(), id, at) {
					if src.GroupID != "" {
						viaGroup--
					} else {
						direct--
					}
				}
				if direct != 0 || viaGroup != 0 {
					t.Fatalf("incorrect grant sources, direct delta %d, group delta %d", direct, viaGroup)
				}
			}

			subject := uuid.NewString()
			first := signIn("alice", subject, []string{group, retained})
			original := principal(first)
			snap := snapshot()
			if len(snap.Groups) != 2 || len(snap.Memberships) != 2 || len(snap.Catalog) != 1 {
				t.Fatal("incomplete initial evidence")
			}
			var groupID string
			for _, g := range snap.Groups {
				if g.Provider == provider && g.Name == group {
					groupID = g.ID
				}
			}
			if groupID == "" {
				t.Fatal("provider group missing")
			}
			entry := snap.Catalog[0].ID
			review, err := policy.PreviewShadow(ctx, "operator", access.Change{Reason: "provider test", Add: []access.Grant{
				{PrincipalID: original, EntryID: entry}, {GroupID: groupID, EntryID: entry},
			}})
			must(err)
			_, err = policy.CommitShadow(ctx, "operator", review.ID, uuid.NewString())
			must(err)
			checkSources(first, 1, 1)

			renamed := signIn("renamed", subject, []string{group, retained})
			if principal(renamed) != original || renamed.user.Username == first.user.Username {
				t.Fatal("rename lost immutable identity")
			}
			checkSources(renamed, 1, 1)
			var reduced session
			if provider == "ldap" {
				directory.record.Store(&pilotLDAPRecord{"renamed", subject, []string{retained}})
				reduced = readSession(refresh(renamed))
			} else {
				// An OIDC refresh has no new directory assertion. Reauthenticate.
				reduced = signIn("renamed", subject, []string{retained})
			}
			if principal(reduced) != original || len(snapshot().Memberships) != 1 {
				t.Fatal("membership reduction failed")
			}
			checkSources(reduced, 1, 0)
			checkSources(first, 1, 0)

			replacement := uuid.NewString()
			if provider == "ldap" {
				directory.record.Store(&pilotLDAPRecord{"renamed", replacement, []string{retained}})
				if w := refresh(reduced); w.Code != http.StatusUnauthorized {
					t.Fatalf("reused DN refresh HTTP %d", w.Code)
				}
			}
			other := signIn("renamed", replacement, []string{retained})
			if principal(other) == original {
				t.Fatal("reused alias inherited principal")
			}
			checkSources(other, 0, 0)
		})
	}
}
