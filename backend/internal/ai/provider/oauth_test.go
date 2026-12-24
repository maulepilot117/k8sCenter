package provider

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/golang-jwt/jwt/v5"
	"github.com/kubecenter/kubecenter/internal/ai"
)

func vertexTestKey(t *testing.T) []byte {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
}

type oauthTestTransport func(*http.Request) (*http.Response, error)

func (f oauthTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestCloudOAuth(t *testing.T) {
	azure := ai.CloudIdentity{Tenant: "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee", Principal: "11111111-2222-3333-4444-555555555555"}
	vertex := ai.CloudIdentity{Principal: "ai-agent@example-project.iam.gserviceaccount.com", Project: "example-project"}
	key := vertexTestKey(t)
	signingKey, err := jwt.ParseRSAPrivateKeyFromPEM(key)
	if err != nil {
		t.Fatal(err)
	}
	for _, provider := range []struct {
		name     string
		issue    func(context.Context, ai.CloudIdentity, []byte, *http.Client) (string, error)
		id       ai.CloudIdentity
		key      []byte
		endpoint string
	}{
		{"azure", azureToken, azure, []byte("secret&+%="), "https://login.microsoftonline.com/" + azure.Tenant + "/oauth2/v2.0/token"},
		{"vertex", vertexToken, vertex, key, "https://oauth2.googleapis.com/token"},
	} {
		t.Run(provider.name, func(t *testing.T) {
			for _, tc := range []struct {
				name   string
				status int
				body   string
			}{
				{"success", 200, `{"access_token":"access","token_type":"Bearer","expires_in":3600}`},
				{"denied", 401, `{"error":"invalid_client","error_description":"private-error"}`},
				{"missing token", 200, `{"expires_in":3600}`},
				{"unknown expiry", 200, `{"access_token":"access"}`},
				{"expired", 200, `{"access_token":"access","expires_in":-1}`},
				{"wrong token type", 200, `{"access_token":"access","token_type":"DPoP","expires_in":3600}`},
				{"invalid bearer", 200, `{"access_token":"secret\r\nsecret","expires_in":3600}`},
			} {
				t.Run(tc.name, func(t *testing.T) {
					calls := 0
					client := &http.Client{Transport: oauthTestTransport(func(r *http.Request) (*http.Response, error) {
						calls++
						defer r.Body.Close()
						if r.Method != "POST" || r.URL.String() != provider.endpoint || r.Header.Get("Authorization") != "" || r.ParseForm() != nil {
							t.Fatal("unexpected OAuth request")
						}
						form := r.PostForm
						if provider.name == "azure" {
							if len(form) != 4 || form.Get("grant_type") != "client_credentials" ||
								form.Get("client_id") != azure.Principal || form.Get("client_secret") != string(provider.key) ||
								form.Get("scope") != "https://ai.azure.com/.default" {
								t.Fatal("incorrect Entra credentials or scope")
							}
						} else {
							if len(form) != 2 || form.Get("grant_type") != "urn:ietf:params:oauth:grant-type:jwt-bearer" {
								t.Fatal("incorrect JWT grant")
							}
							claims := jwt.MapClaims{}
							_, err := jwt.ParseWithClaims(form.Get("assertion"), claims,
								func(*jwt.Token) (any, error) { return &signingKey.PublicKey, nil },
								jwt.WithValidMethods([]string{"RS256"}), jwt.WithIssuer(vertex.Principal),
								jwt.WithAudience(provider.endpoint), jwt.WithExpirationRequired())
							if err != nil || claims["scope"] != "https://www.googleapis.com/auth/cloud-platform" || claims["sub"] != nil {
								t.Fatal("incorrect service account assertion")
							}
						}
						return &http.Response{
							StatusCode: tc.status,
							Header:     http.Header{"Content-Type": {"application/json"}},
							Body:       io.NopCloser(strings.NewReader(tc.body)),
						}, nil
					})}
					got, err := provider.issue(t.Context(), provider.id, provider.key, client)
					if calls != 1 {
						t.Fatalf("exchanges = %d", calls)
					}
					if tc.name == "success" {
						if got != "access" || err != nil {
							t.Fatal("token exchange failed")
						}
					} else if got != "" || err != ErrAuthentication {
						t.Fatal("expected sanitized authentication failure")
					}
				})
			}
			t.Run("invalid credentials", func(t *testing.T) {
				client := &http.Client{Transport: oauthTestTransport(func(*http.Request) (*http.Response, error) {
					t.Fatal("invalid credential reached network")
					return nil, nil
				})}
				var badKey []byte
				if provider.name == "vertex" {
					badKey = []byte(`{"token_uri":"https://example.invalid/token","private_key":"secret"}`)
				}
				if got, err := provider.issue(t.Context(), provider.id, badKey, client); got != "" || err != ErrAuthentication {
					t.Fatal("invalid credential accepted")
				}
			})
		})
	}
}
